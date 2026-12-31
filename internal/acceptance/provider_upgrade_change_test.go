package acceptance

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/apiaudit"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// upgradeCreateToken is the create token the cluster walkthrough takes after
// the upgrade. A pipeline passes one value on every run, through the
// environment, so every command here gets the same one.
const upgradeCreateToken = "upgraded-cluster-create-token"

// changedWalkthrough is the walkthrough directory this build changes after
// the upgrade's empty plan.
const changedWalkthrough = "cluster"

// upgradeEnv is the environment a walkthrough directory's commands run in:
// for the changed one, the create token as a pipeline passes it. The previous
// release declares no create_token variable, so it ignores it. nil is the
// suite's environment.
func upgradeEnv(dir string) []string {
	if dir != changedWalkthrough {
		return nil
	}
	return append(quietEnviron(), "TF_VAR_create_token="+upgradeCreateToken)
}

// The lines of the previous release's cluster walkthrough that the change
// after the upgrade edits.
const (
	walkthroughPoolCount   = "node_count = coalesce(local.workers.node_count_min, 0)"
	walkthroughDisplayName = "  display_name = \"${var.prefix} walkthrough\"\n"
)

// TestAccPipeline_ScaleAClusterFromThePreviousRelease scales a cluster created
// by the previous release, sets its token, moves it, adopts it, and destroys it
// in the original state. Running this test separately keeps the wait for a new
// server from blocking the upgrade test.
func TestAccPipeline_ScaleAClusterFromThePreviousRelease(t *testing.T) {
	only, except := strings.Fields(os.Getenv("DIRS")), strings.Fields(os.Getenv("UPGRADE_EXCEPT"))
	if len(only) > 0 && !slices.Contains(only, changedWalkthrough) || slices.Contains(except, changedWalkthrough) {
		t.Logf("not run: DIRS or UPGRADE_EXCEPT leaves out %s, whose cluster this scales", changedWalkthrough)
		return
	}
	t.Setenv("DIRS", changedWalkthrough)
	t.Setenv("UPGRADE_EXCEPT", "")
	up, ok := setUpUpgrade(t)
	if !ok {
		return
	}
	up.change = upgradeChange{testmatrix.UpgradeScaleCase, scaleAfterPreviousRelease}
	up.runWalkthroughs(t, func(*tfjson.State) {})
}

// madeByPrevious is the cluster of cluster/, as the platform held it before
// this build changed anything.
type madeByPrevious struct {
	upgradedClusterRow
	addr, path, madeUID, pool string
	sizes                     map[string]int
}

func clusterMadeByPrevious(t *testing.T, up upgradeRun, w walkthroughDir) madeByPrevious {
	t.Helper()
	addr := clusterType + ".walkthrough"
	before := upgradedCluster(t, w, addr)
	path := before.path()
	if want := up.clusterPath(); path != want {
		t.Fatalf("the cluster is at %s, and a failed create would have looked for its leftover at %s", path, want)
	}
	// The previous release stored no UID. Use the one from its create response.
	read := landscapeRead(t, path, http.StatusOK)
	pools, err := poolCounts(read)
	var made struct {
		UID string `json:"uid"`
	}
	if err == nil {
		err = json.Unmarshal(read, &made)
	}
	if err != nil || made.UID == "" {
		t.Fatalf("reading the cluster the previous release made: %v: %s", err, read)
	}
	if *w.madeUID == "" || made.UID != *w.madeUID {
		t.Fatalf("the cluster at %s has UID %q, and the platform answered the create with %q", path, made.UID, *w.madeUID)
	}
	if len(before.pools) != 1 {
		t.Fatalf("the walkthrough's cluster names pools %v, want one", before.pools)
	}
	pool := before.pools[0]

	if _, ok := pools[pool]; !ok {
		t.Fatalf("the platform did not report pool %s on cluster %s", pool, before.id)
	}
	return madeByPrevious{upgradedClusterRow: before, addr: addr, path: path, madeUID: *w.madeUID, pool: pool, sizes: pools}
}

// scaleAfterPreviousRelease checks scaling with a saved plan on the previous
// release's cluster, sets on_create_timeout = "keep" and a write-only create
// token, then moves and destroys the cluster in the original state.
func scaleAfterPreviousRelease(t *testing.T, up upgradeRun, w walkthroughDir) {
	w.t = t
	c := clusterMadeByPrevious(t, up, w)
	step(t, testmatrix.UpgradeResize, func(t *testing.T) {
		w := w
		w.t = t
		w.resizeWithoutToken(c, up.landscape != landscapeKind)
	})
	w.setTokenAfterUpgrade(c)
	if up.landscape == landscapeFake {
		t.Run("import the original UID into an empty backend", func(t *testing.T) {
			adoptWithoutState(t, c)
		})
	}
	adoptAfterUpgrade(t, w, c)
}

// workflowAfterUpgrade sets a create token on the previous release's cluster
// and adopts it in place. It then simulates state loss, adopts the cluster
// again, and destroys it from the new state.
func workflowAfterUpgrade(t *testing.T, up upgradeRun, w walkthroughDir) {
	w.t = t
	c := clusterMadeByPrevious(t, up, w)
	w.setTokenAfterUpgrade(c)
	moveAfterUpgrade(t, w, c)
	// Cleanup runs destroy from the original state even if the cluster is already
	// gone. An adopt-only configuration would refuse to plan that destroy.
	w.edit("main.tf", replaceOnce("adopt_only = true", "adopt_only = false"))
	p := adoptWithoutState(t, c)
	start := p.recorder.mark()
	p.apply("destroy")
	p.confirmDestroyed(c.madeUID, start)
	p.requireNoManagedState()
	t.Logf("destroyed from the new state: the apply saw %s gone", c.path)
}

// setTokenAfterUpgrade sets the create token and nothing else on the platform.
func (w walkthroughDir) setTokenAfterUpgrade(c madeByPrevious) {
	t, addr, path, pools := w.t, c.addr, c.path, c.sizes
	t.Helper()
	w.edit("main.tf", func(s string) (string, error) {
		s, err := replaceOnce(walkthroughDisplayName,
			walkthroughDisplayName+"  on_create_timeout = \"keep\"\n  create_token      = var.create_token\n")(s)
		return s + "\nvariable \"create_token\" {\n  type      = string\n  ephemeral = true\n}\n", err
	})
	w.appliesSaved("create-token", addr, "update")
	var tagged struct {
		Tags map[string]string `json:"tags"`
	}
	read := landscapeRead(t, path, http.StatusOK)
	if got, err := poolCounts(read); err != nil || !maps.Equal(got, pools) {
		t.Fatalf("setting the token changed pool sizes: got %v, want %v: %v", got, pools, err)
	}
	if err := json.Unmarshal(read, &tagged); err != nil {
		t.Fatal(err)
	}
	if got := tagged.Tags[createTokenKey]; got != upgradeCreateToken {
		t.Errorf("the platform's %s tag is %q, want the configured token", createTokenKey, got)
	} else {
		t.Logf("the platform's %s tag is the configured token", createTokenKey)
	}
	w.sameUID(addr, c.madeUID)
	if state := w.run("state", "pull"); strings.Contains(state, upgradeCreateToken) {
		t.Error("the write-only create token is in state")
	}
}

// scaleAfterUpgrade returns the size to keep when setting the token and adopting.
func (w walkthroughDir) scaleAfterUpgrade(addr, path, pool, uid string, nodes int) int {
	w.t.Helper()
	const grow = walkthroughPoolCount + " + 1"
	w.edit("main.tf", replaceOnce(walkthroughPoolCount, grow))
	w.appliesSaved("scale", addr, "update")
	if got, err := poolCounts(landscapeRead(w.t, path, http.StatusOK)); err != nil || got[pool] != nodes+1 {
		w.t.Fatalf("after the scale the platform's pool %s has %d nodes, want %d: %v", pool, got[pool], nodes+1, err)
	}
	w.sameUID(addr, uid)
	w.t.Logf("scaled pool %s of %s, uid %s, from %d to %d nodes", pool, addr, uid, nodes, nodes+1)
	return nodes + 1
}

// replaceOnce is an edit that replaces old with replacement, and fails unless
// old is there exactly once.
func replaceOnce(old, replacement string) func(string) (string, error) {
	return func(s string) (string, error) {
		if n := strings.Count(s, old); n != 1 {
			return s, fmt.Errorf("%q is there %d times, want once", old, n)
		}
		return strings.Replace(s, old, replacement, 1), nil
	}
}

// upgradedClusterRow is what the change after the upgrade reads of the
// cluster from state.
type upgradedClusterRow struct {
	id, uid, region, project string
	clusterType, displayName string
	pools                    []string
}

func (r upgradedClusterRow) path() string {
	return fmt.Sprintf("/v1/regions/%s/projects/%s/compute/clusters/%s", r.region, r.project, r.id)
}

func upgradedCluster(t *testing.T, w walkthroughDir, addr string) upgradedClusterRow {
	t.Helper()
	var state tfjson.State
	w.decode(&state, "show", "-json")
	if state.Values == nil {
		t.Fatal("the upgraded state is empty")
	}
	for _, r := range state.Values.RootModule.Resources {
		if r.Address != addr {
			continue
		}
		str := func(k string) string {
			if s, ok := r.AttributeValues[k].(string); ok {
				return s
			}
			return ""
		}
		row := upgradedClusterRow{
			id: str("id"), uid: str("uid"), region: str("region"), project: str("project"),
			clusterType: str("cluster_type"), displayName: str("display_name"),
		}
		if pools, ok := r.AttributeValues["node_pool"].(map[string]any); ok {
			for id := range pools {
				row.pools = append(row.pools, id)
			}
		}
		return row
	}
	t.Fatalf("no %s in the upgraded state", addr)
	return upgradedClusterRow{}
}

// appliesSaved plans into a file, fails unless addr's planned actions are
// want and nothing else managed changes, applies that file, and then, unless
// it destroyed, fails unless the next plan is empty.
func (w walkthroughDir) appliesSaved(step, addr string, want string, planArgs ...string) {
	w.t.Helper()
	file := step + ".plan"
	w.run(append([]string{"plan", "-input=false", "-out=" + file}, planArgs...)...)
	var changed []string
	for _, rc := range w.plan(file).ResourceChanges {
		if rc.Mode == tfjson.ManagedResourceMode && !rc.Change.Actions.NoOp() {
			changed = append(changed, rc.Address+" "+joinActions(rc.Change.Actions))
		}
	}
	if !slices.Equal(changed, []string{addr + " " + want}) {
		w.t.Fatalf("%s: the saved plan changes %q, want only %s %s", step, changed, addr, want)
	}
	w.run("apply", "-input=false", file)
	if slices.Contains(planArgs, "-destroy") {
		return
	}
	if out, err := w.try("plan", "-detailed-exitcode", "-input=false"); err != nil {
		w.t.Fatalf("%s: the plan after it isn't empty: %v\n%s", step, err, out)
	}
}

func (w walkthroughDir) sameUID(addr, uid string) {
	w.t.Helper()
	if got := upgradedCluster(w.t, w, addr).uid; got != uid {
		w.t.Fatalf("%s's uid in state is %s, want %s, the cluster the previous release made", addr, got, uid)
	}
}

// landscapeRead reads path from the endpoint the upgrade test applies
// against, the fake, a kind stack or a landscape, with the credential the
// walkthroughs use, and fails unless it answers status. It waits out a 429,
// and for a 404 it polls while the delete settles.
func landscapeRead(t *testing.T, path string, status int) []byte {
	t.Helper()
	got, body := landscapeAnswer(t, path, status)
	if got != status {
		t.Fatalf("reading %s answered %d, want %d: %s", path, got, status, body)
	}
	return body
}

// landscapePause is how long landscapeAnswer leaves between two reads.
var landscapePause = 2 * time.Second

func landscapeAnswer(t *testing.T, path string, status int) (int, []byte) {
	t.Helper()
	if status == http.StatusNotFound {
		return waitForUpgradeDeletion(t, path)
	}
	base := os.Getenv(provider.EnvVar("ENDPOINT"))
	token := landscapeToken(t, base)
	var got int
	var body []byte
	testwait.Retry(t.Context(), 60, 0, func(_ int) (bool, time.Duration) {
		req, err := http.NewRequest(http.MethodGet, base+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := harnessHTTP.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err = readAndClose(resp)
		if err != nil {
			t.Fatal(err)
		}
		if got = resp.StatusCode; got != http.StatusTooManyRequests {
			return true, 0
		}
		return false, landscapePause
	})
	return got, body
}

// The generated client refreshes expiring tokens and retries a rejected
// bearer once. A second 401 or a 403 with a reason ends the check immediately.
func waitForUpgradeDeletion(t *testing.T, path string) (int, []byte) {
	t.Helper()
	parts := strings.Split(path, "/")
	if len(parts) != 9 || parts[2] != "regions" || parts[4] != "projects" || parts[7] != "clusters" {
		t.Fatalf("unexpected cluster path %q", path)
	}
	credential := k0rdent.NewServiceAccountCredential(os.Getenv(provider.EnvVar("CLIENT_ID")), os.Getenv(provider.EnvVar("CLIENT_SECRET")), nil)
	api, err := k0rdent.New(os.Getenv(provider.EnvVar("ENDPOINT")), k0rdent.WithCredential(credential),
		k0rdent.WithUserAgent(apiaudit.HarnessUserAgent), k0rdent.WithTransport(harnessHTTP.Transport),
		k0rdent.WithTimeout(harnessCallLimit))
	if err != nil {
		t.Fatal(err)
	}
	var got int
	var body []byte
	ctx := t.Context()
	attempts := 60
	if os.Getenv("UPGRADE_REAL") == "1" && os.Getenv("ACC_REAL_PIPELINE_WAIT_SECONDS") != "" {
		var cancel context.CancelFunc
		deadline := pipelineDeadline(t)
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
		attempts = int(time.Until(deadline)/time.Second) + 1
	}
	testwait.Retry(ctx, attempts, 0, func(_ int) (bool, time.Duration) {
		got, body, err = readUpgradeDeletion(ctx, api, parts, t.Logf)
		var mint *k0rdent.APIError
		if errors.As(err, &mint) && mint.StatusCode == http.StatusTooManyRequests {
			delay, _ := behavior.ParseRetryAfter(mint.Header.Get("Retry-After"), time.Now())
			return false, max(delay, landscapePause)
		}
		if err != nil {
			t.Fatal(err)
		}
		return got != http.StatusOK && got != http.StatusTooManyRequests, landscapePause
	})
	return got, body
}

// Each answered poll starts the next one with a fresh outage allowance.
func readUpgradeDeletion(ctx context.Context, api *k0rdent.ClientWithResponses, parts []string, logf func(string, ...any)) (int, []byte, error) {
	outage := readOutage{logf: logf}
	read := "GET " + strings.Join(parts, "/")
	for {
		resp, err := api.GetCluster(ctx, parts[3], parts[5], parts[8], nil)
		if err == nil {
			body, readErr := readAndClose(resp)
			switch {
			case resp.StatusCode == http.StatusUnauthorized:
				return resp.StatusCode, nil, nil
			case readErr != nil:
				err = &droppedBody{readErr}
			case resp.StatusCode == http.StatusForbidden:
				err = &unexpectedAnswer{request: read, status: resp.StatusCode, want: []int{http.StatusNotFound}, body: body}
				if !outage.forbidden.passing(err) {
					return resp.StatusCode, nil, nil
				}
			case resp.StatusCode == http.StatusNotFound && !k0rdent.NewAPIError(resp, body).IsServiceNotFound():
				err = errGatewayNotFound
			case resp.StatusCode >= 500 && resp.StatusCode < 600:
				err = &unexpectedAnswer{request: read, status: resp.StatusCode, want: []int{http.StatusNotFound}}
			default:
				return resp.StatusCode, body, nil
			}
		} else {
			var mint *k0rdent.APIError
			if errors.As(err, &mint) && mint.StatusCode < 500 || !passingOutage(err) {
				return 0, nil, err
			}
		}
		if stop := outage.retry(ctx, read, err); stop != nil {
			return 0, nil, stop
		}
	}
}

func landscapeToken(t *testing.T, base string) string {
	t.Helper()
	token, err := mintLandscapeToken(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// mintLandscapeToken waits out a throttled mint for as long as ctx lasts.
func mintLandscapeToken(ctx context.Context, base string) (string, error) {
	payload, err := json.Marshal(map[string]string{
		"grant_type": "client_credentials", "client_id": os.Getenv(provider.EnvVar("CLIENT_ID")),
		"client_secret": os.Getenv(provider.EnvVar("CLIENT_SECRET")),
	})
	if err != nil {
		return "", err
	}
	var token string
	if !testwait.Retry(ctx, 11, 0, func(attempt int) (bool, time.Duration) {
		var wait time.Duration
		token, wait, err = askLandscapeToken(ctx, base, payload)
		return wait == 0 || attempt == 11, wait
	}) {
		return "", fmt.Errorf("minting a token at %s: %w", base, cmp.Or(ctx.Err(), err))
	}
	return token, err
}

// askLandscapeToken asks once. The wait is set only if the mint was throttled.
func askLandscapeToken(ctx context.Context, base string, payload []byte) (string, time.Duration, error) {
	const path = "/v1/regions/global/auth/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(payload))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := hardwareMintClient(harnessHTTP)
	resp, err := client.Do(req)
	if err != nil {
		return "", 0, err
	}
	body, err := readAndClose(resp)
	if err != nil {
		return "", 0, &droppedBody{err}
	}
	var minted struct {
		AccessToken string `json:"access_token"`
	}
	if json.Unmarshal(body, &minted) == nil && minted.AccessToken != "" {
		return minted.AccessToken, 0, nil
	}
	refused := &unexpectedAnswer{request: "POST " + base + path, status: resp.StatusCode, want: []int{http.StatusOK}}
	if resp.StatusCode != http.StatusTooManyRequests {
		return "", 0, refused
	}
	wait := 10 * time.Second
	if s, perr := strconv.Atoi(resp.Header.Get("Retry-After")); perr == nil && s > 0 {
		wait = time.Duration(s) * time.Second
	}
	return "", wait, refused
}

func readAndClose(resp *http.Response) ([]byte, error) {
	defer func() { _ = resp.Body.Close() }()
	var b bytes.Buffer
	_, err := b.ReadFrom(resp.Body)
	return b.Bytes(), err
}

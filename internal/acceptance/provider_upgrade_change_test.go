package acceptance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"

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

// changeAfterUpgrade is the rest of the release rule, on the cluster
// walkthrough the previous release built: this build scales its worker pool
// by one, adds on_create_timeout = "keep" and a write-only create token, and
// destroys it. Each step applies a saved plan, as a pipeline does, and each
// change is planned in place and leaves the next plan empty.
func changeAfterUpgrade(t *testing.T, w walkthroughDir) {
	w.t = t
	addr := clusterType + ".walkthrough"
	before := upgradedCluster(t, w, addr)
	path := fmt.Sprintf("/v1/regions/%s/projects/%s/compute/clusters/%s", before.region, before.project, before.id)
	// The previous release stored no uid, so the cluster it made is the one the platform holds now.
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
	if len(before.pools) != 1 {
		t.Fatalf("the walkthrough's cluster names pools %v, want one", before.pools)
	}
	pool := before.pools[0]

	w.edit("main.tf", replaceOnce(walkthroughPoolCount, walkthroughPoolCount+" + 1"))
	w.appliesSaved("scale", addr, "update")
	if got, err := poolCounts(landscapeRead(t, path, http.StatusOK)); err != nil || got[pool] != pools[pool]+1 {
		t.Fatalf("after the scale the platform's pool %s has %d nodes, want %d: %v", pool, got[pool], pools[pool]+1, err)
	}
	w.sameUID(addr, made.UID)
	t.Logf("scaled pool %s of cluster %s, uid %s, from %d to %d nodes", pool, before.id, made.UID, pools[pool], pools[pool]+1)

	w.edit("main.tf", func(s string) (string, error) {
		s, err := replaceOnce(walkthroughDisplayName,
			walkthroughDisplayName+"  on_create_timeout = \"keep\"\n  create_token      = var.create_token\n")(s)
		return s + "\nvariable \"create_token\" {\n  type      = string\n  ephemeral = true\n}\n", err
	})
	w.appliesSaved("create-token", addr, "update")
	var tagged struct {
		Tags map[string]string `json:"tags"`
	}
	if err := json.Unmarshal(landscapeRead(t, path, http.StatusOK), &tagged); err != nil {
		t.Fatal(err)
	}
	if got := tagged.Tags[createTokenKey]; got != upgradeCreateToken {
		t.Errorf("the platform's %s tag is %q, want the configured token", createTokenKey, got)
	} else {
		t.Logf("the platform's %s tag is the configured token", createTokenKey)
	}
	w.sameUID(addr, made.UID)
	if state := w.run("state", "pull"); strings.Contains(state, upgradeCreateToken) {
		t.Error("the write-only create token is in state")
	}

	w.appliesSaved("destroy", addr, "delete", "-destroy")
	var after tfjson.State
	w.decode(&after, "show", "-json")
	if after.Values != nil && len(after.Values.RootModule.Resources) > 0 {
		t.Errorf("state still holds %d resources after the destroy", len(after.Values.RootModule.Resources))
	}
	landscapeRead(t, path, http.StatusNotFound)
	t.Logf("destroyed: %s answers 404", path)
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
	pools                    []string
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
		row := upgradedClusterRow{id: str("id"), uid: str("uid"), region: str("region"), project: str("project")}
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
// and for a 404 it reads again for two minutes while the delete settles.
func landscapeRead(t *testing.T, path string, status int) []byte {
	t.Helper()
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
		if got = resp.StatusCode; got == status || got != http.StatusTooManyRequests && status != http.StatusNotFound {
			return true, 0
		}
		return false, 2 * time.Second
	})
	if got != status {
		t.Fatalf("reading %s answered %d, want %d: %s", path, got, status, body)
	}
	return body
}

func landscapeToken(t *testing.T, base string) string {
	t.Helper()
	payload, err := json.Marshal(map[string]string{
		"grant_type": "client_credentials", "client_id": os.Getenv(provider.EnvVar("CLIENT_ID")),
		"client_secret": os.Getenv(provider.EnvVar("CLIENT_SECRET")),
	})
	if err != nil {
		t.Fatal(err)
	}
	var token string
	testwait.Retry(t.Context(), 11, 0, func(attempt int) (bool, time.Duration) {
		resp, err := harnessHTTP.Post(base+"/v1/regions/global/auth/token", "application/json", bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		body, err := readAndClose(resp)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode == http.StatusTooManyRequests && attempt < 11 {
			wait := 10 * time.Second
			if s, perr := strconv.Atoi(resp.Header.Get("Retry-After")); perr == nil && s > 0 {
				wait = time.Duration(s) * time.Second
			}
			return false, wait
		}
		var minted struct {
			AccessToken string `json:"access_token"`
		}
		if json.Unmarshal(body, &minted) != nil || minted.AccessToken == "" {
			t.Fatalf("minting a token at %s answered %s", base, resp.Status)
		}
		token = minted.AccessToken
		return true, 0
	})
	return token
}

func readAndClose(resp *http.Response) ([]byte, error) {
	defer func() { _ = resp.Body.Close() }()
	var b bytes.Buffer
	_, err := b.ReadFrom(resp.Body)
	return b.Bytes(), err
}

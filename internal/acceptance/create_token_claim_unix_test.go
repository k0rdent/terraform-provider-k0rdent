//go:build unix

package acceptance

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/hashicorp/hcl/v2/hclwrite"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

const claimTokenVariable = `
variable "create_token" {
  type      = string
  ephemeral = true
}
`

const (
	claimTokenInput = "  create_token = var.create_token\n"
	claimEditedTags = "  tags = { team = \"edited\" }\n"
)

func claimClusterConfig(label, name, display string, workers int, extra string) string {
	config := fmt.Sprintf(`
resource %q %q {
  id           = %q
  cluster_type = %q
  display_name = %q
  node_pool = {
    "control-plane" = { node_count = 1 }
    %q = { node_count = %d }
  }
  timeouts { create = "10m" }
%s}
`, clusterType, label, name, clusterTypeRef, display, accWorkerPool, workers, extra)
	return string(hclwrite.Format([]byte(config)))
}

func TestAccCreateToken_ClusterClaimAfterRunnerLossAppliesEdits(t *testing.T) {
	fakeOnly(t, "it kills the runner after the fake accepts a create")
	t.Parallel()
	for _, tc := range []struct {
		name     string
		token    bool
		workers  int
		editTags string
	}{
		{name: "token-tags", token: true, workers: 2, editTags: claimEditedTags},
		{name: "no-explicit-token", workers: 2, editTags: claimEditedTags},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "acc-claim-edit-" + tc.name
			c := newCLIRun(t)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
			recorder := newPipelineRecorder(t, endpoint)
			c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
			var variables, token string
			if tc.token {
				variables, token = claimTokenVariable, claimTokenInput
				c.addEnv("TF_VAR_create_token", name)
			}
			c.write(variables + claimClusterConfig("test", name, createsSlowly, 2, token))

			gate := recorder.holdAcceptedWrite(t, http.MethodPost, clusterCollection)
			killClaimApply(t, c, gate.accepted, gate.release)
			requireNoManagedState(t, c)
			uid := fakeUID(t, clusterAPIPath(name))
			requireClaimPosts(t, recorder, http.StatusCreated)

			c.write(variables + claimClusterConfig("test", name, createsSlowly, tc.workers, token+tc.editTags))
			if tc.token {
				requireEditedClaim(t, c, name, uid, tc.workers, tc.editTags != "")
				requireClaimPosts(t, recorder, http.StatusCreated)
			} else {
				out, code := c.runCode("apply", "-auto-approve")
				if code != 1 {
					t.Fatalf("apply without a create token exited %d, want 1:\n%s", code, out)
				}
				mustSay(t, "apply without a create token", out, "already exists",
					"put this line in the resource, and apply again", adoptLine(uid))
				requireNoManagedState(t, c)
				requireClaimPlatform(t, name, uid, 2, "")
				requireClaimPosts(t, recorder, http.StatusCreated)

				c.write(claimClusterConfig("test", name, createsSlowly, tc.workers, "  "+adoptLine(uid)+"\n"+tc.editTags))
				c.step("follow the advice", 0, "its UID is the one in `adopt_uid`", "apply", "-auto-approve")
				assertClusterInstance(t, c, uid, "active", false)
				requireClaimPlatform(t, name, uid, tc.workers, "edited")
				requireClaimPosts(t, recorder, http.StatusCreated)
				c.must("plan", "-detailed-exitcode")

				c.write(claimClusterConfig("test", name, createsSlowly, tc.workers, tc.editTags))
				unchanged := clusterWrites(t, clusterAPIPath(name))
				c.step("remove adopt_uid", 0, "0 added, 1 changed, 0 destroyed", "apply", "-auto-approve")
				unchanged("removing adopt_uid")
			}
		})
	}
}

// A create that leaves a pool out gets it at the default of the ClusterType
// version the platform bound. The retry recovers that cluster, also when the
// ClusterType's current version has another default by then, and the pool
// stays out of state as after a finished create.
func TestAccCreateToken_ClusterClaimAfterRunnerLossAcceptsDefaultPools(t *testing.T) {
	fakeOnly(t, "it kills the runner after the fake accepts a create")
	t.Parallel()
	for _, tc := range []struct {
		name, pool, edit string
		newVersion       bool
	}{
		{name: "same-config", pool: accWorkerPool},
		{name: "edited-tags", pool: accWorkerPool, edit: claimEditedTags},
		{name: "new-version", pool: accWorkerPool, newVersion: true},
		{name: "empty-node-pool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "acc-claim-default-" + tc.name
			c := newCLIRun(t)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
			recorder := newPipelineRecorder(t, endpoint)
			c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
			c.addEnv("TF_VAR_create_token", name)
			pools, managed := "", []string(nil)
			if tc.pool != "" {
				pools, managed = fmt.Sprintf("%q = { node_count = 1 }", tc.pool), []string{tc.pool}
			}
			config := func(extra string) string {
				return claimTokenVariable + string(hclwrite.Format(fmt.Appendf(nil, `
resource %q "test" {
  id           = %q
  cluster_type = %q
  display_name = %q
  node_pool    = { %s }
%s%s}
`, clusterType, name, clusterTypeRef, createsSlowly, pools, claimTokenInput, extra)))
			}
			c.write(config(""))
			gate := recorder.holdAcceptedWrite(t, http.MethodPost, clusterCollection)
			killClaimApply(t, c, gate.accepted, gate.release)
			requireNoManagedState(t, c)
			uid := fakeUID(t, clusterAPIPath(name))
			if tc.newVersion {
				recorder.setResponseEdit(publishControlPlaneDefault(t, 3))
			}

			c.write(config(tc.edit))
			mustSay(t, "retry apply", c.must("apply", "-auto-approve"), "its create token matches")
			assertClusterInstance(t, c, uid, "active", false)
			requireClaimPosts(t, recorder, http.StatusCreated)
			c.must("plan", "-detailed-exitcode")
			c.must("plan", "-refresh-only", "-detailed-exitcode")
			requireStatePools(t, c, managed)
			c.must("destroy", "-auto-approve")
		})
	}
}

// publishControlPlaneDefault makes the ClusterType's current version one
// whose control-plane pool has another default. The fake keeps one default
// for every version, so the answer is edited on its way out.
func publishControlPlaneDefault(t *testing.T, count int) func(*http.Response) error {
	return func(resp *http.Response) error {
		if !pipelineResponseIs(resp, http.MethodGet, clusterTypeRef, http.StatusOK) {
			return nil
		}
		return editPipelineResponseBody(resp, func(row map[string]any) {
			row["version"], row["versionId"] = 4, "44444444-4444-4444-4444-444444444444"
			delete(row, "selfLink")
			if pools, ok := row["nodePools"].([]any); ok {
				for _, entry := range pools {
					if pool, ok := entry.(map[string]any); ok && pool["id"] == accControlPlanePool {
						pool["nodeCountDefault"] = count
						return
					}
				}
			}
			t.Error("the ClusterType has no control-plane pool")
		})
	}
}

// requireStatePools checks that state's `node_pool` holds only want.
func requireStatePools(t *testing.T, c *cliRun, want []string) {
	t.Helper()
	var state struct {
		Resources []struct {
			Instances []struct {
				Attributes struct {
					NodePool map[string]any `json:"node_pool"`
				} `json:"attributes"`
			} `json:"instances"`
		} `json:"resources"`
	}
	if err := json.Unmarshal([]byte(c.must("state", "pull")), &state); err != nil || len(state.Resources) != 1 || len(state.Resources[0].Instances) != 1 {
		t.Fatalf("state doesn't hold one cluster: %v", err)
	}
	got := slices.Sorted(maps.Keys(state.Resources[0].Instances[0].Attributes.NodePool))
	if !slices.Equal(got, want) {
		t.Errorf("state manages pools %v, want %v", got, want)
	}
}

// A pool's size can change, so a takeover sends the configured one before it
// saves a row. It leaves a pool alone that the configuration doesn't have.
func TestAccCreateToken_ClusterClaimAfterRunnerLossSettlesPoolMismatches(t *testing.T) {
	fakeOnly(t, "it kills the runner after the fake accepts a cluster create")
	t.Parallel()
	for _, tc := range []struct {
		name    string
		workers int
	}{
		{"extra-pool", 2},
		{"different-count", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkClusterClaimPoolMismatch(t, tc.name, tc.workers)
		})
	}
}

func TestAccCreateToken_ClusterClaimChecksTheExistingSSHUser(t *testing.T) {
	fakeOnly(t, "it recovers a cluster after dropping local state")
	t.Parallel()
	const name = "acc-claim-existing-ssh"
	c := newCLIRun(t)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	recorder := newPipelineRecorder(t, endpoint)
	c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
	c.addEnv("TF_VAR_create_token", name)
	config := func(user string) string {
		return claimTokenVariable + claimClusterConfig("test", name, "acceptance", 2,
			claimTokenInput+"  ssh_access = ["+user+"]\n")
	}
	c.write(config(sshAdam))
	c.must("apply", "-auto-approve")
	path := clusterAPIPath(name)
	uid := fakeUID(t, path)
	c.must("state", "rm", clusterAddr)

	c.write(config(strings.Replace(sshAdam, `"Adam"`, `"Changed"`, 1)))
	noWrites := clusterWrites(t, path)
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("claim with different SSH access exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "claim with different SSH access", out, "Cannot confirm a create-only setting",
		"The requested SSH users or keys differ", "Nothing was changed or recorded in state")
	noWrites("refused SSH claim")
	requireNoManagedState(t, c)

	c.write(config(sshAdam))
	c.must("apply", "-auto-approve")
	assertClusterInstance(t, c, uid, "active", false)
	requireClaimPosts(t, recorder, http.StatusCreated)
	c.must("destroy", "-auto-approve")
}

func checkClusterClaimPoolMismatch(t *testing.T, mismatch string, workers int) {
	t.Helper()
	name := "acc-claim-" + mismatch
	api := clusterAPIPath(name)
	c := newCLIRun(t)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	recorder := newPipelineRecorder(t, endpoint)
	c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
	c.addEnv("TF_VAR_create_token", name)
	config := func(count int) string {
		return claimTokenVariable + claimClusterConfig("test", name, createsSlowly, count, claimTokenInput)
	}
	c.write(config(2))
	gate := recorder.holdAcceptedWrite(t, http.MethodPost, clusterCollection)
	killClaimApply(t, c, gate.accepted, gate.release)
	requireNoManagedState(t, c)
	if mismatch == "extra-pool" {
		recorder.setResponseEdit(func(resp *http.Response) error {
			if !pipelineResponseIs(resp, http.MethodGet, api, http.StatusOK) {
				return nil
			}
			return editPipelineResponseBody(resp, func(row map[string]any) {
				pools, ok := row["nodePools"].([]any)
				if !ok {
					t.Error("the fake cluster has no node pools")
					return
				}
				row["nodePools"] = append(pools, map[string]any{"id": "extra", "nodeCount": 2})
				row["nodeCount"] = 5
			})
		})
	}
	uid := fakeUID(t, api)
	mark := recorder.mark()
	c.write(config(workers))
	mustSay(t, "claim plan", c.must("plan"), "This apply takes it over, because its create token matches.")
	requireEditedClaim(t, c, name, uid, workers, false)
	requireStatePools(t, c, []string{accControlPlanePool, accWorkerPool})
	var want []pipelineRequest
	if mismatch == "different-count" {
		want = append(want, pipelineRequest{method: http.MethodPost, path: api + "/scale", status: http.StatusOK})
	}
	if got := recorder.writesSince(mark); !slices.Equal(got, want) {
		t.Errorf("the claim of a cluster with %s sent %v, want %v", mismatch, got, want)
	}
}

func TestAccCreateToken_ClusterClaimAfterHTTPBackendRunnerLossAppliesEdits(t *testing.T) {
	fakeOnly(t, "it kills the runner before HTTP backend state is written")
	t.Parallel()
	name, dependent := "acc-claim-edit-http", "acc-claim-edit-http-after"
	c := newCLIRunWithConfig(t, func() string { return pipelineFastMirror.rc(t) })
	t.Cleanup(func() {
		cancelAndRemoveFromFake(t, dependent)
		cancelAndRemoveFromFake(t, name)
	})
	backend := newPipelineStateBackend(t)
	const statePath = "/claim"
	backend.attach(c, statePath)
	c.addEnv("TF_VAR_create_token", name)
	module := func(tags string) string {
		return "terraform {\n  backend \"http\" {}\n}\n" + claimTokenVariable +
			claimClusterConfig("test", name, "claim", 2, claimTokenInput+tags) +
			claimClusterConfig("after", dependent, "claim", 2, "  depends_on = ["+clusterType+".test]\n")
	}
	c.write(module(""))
	c.must("init", "-input=false")

	recorder := newPipelineRecorder(t, endpoint)
	var posts atomic.Int32
	waiting, release := make(chan struct{}), make(chan struct{})
	proxyClusterRequestsTo(t, c, recorder.endpoint, nil, func(_ http.ResponseWriter, req *http.Request) bool {
		// The dependency ensures this POST starts only after the first Create returns.
		if req.Method != http.MethodPost || req.URL.Path != clusterCollection || posts.Add(1) != 2 {
			return false
		}
		close(waiting)
		<-release
		return true
	})
	killClaimApply(t, c, waiting, release, "-lock=false")
	if counts := backend.methodCounts(statePath); counts[http.MethodGet] == 0 || counts[http.MethodPost] != 0 {
		t.Fatalf("backend methods before retry = %v, want a read and no state writes", counts)
	}
	requireNoManagedState(t, c)
	path := clusterAPIPath(name)
	checkFakeStateNow(t, name, "active")
	uid := fakeUID(t, path)
	requireClaimPosts(t, recorder, http.StatusCreated)

	c.write(module(claimEditedTags))
	requireEditedClaim(t, c, name, uid, 2, true)
	checkFakeStateNow(t, dependent, "active")
	requireClaimPosts(t, recorder, http.StatusCreated, http.StatusCreated)
}

func TestAccCreateToken_ClusterClaimAfterRunnerLossRefusesCreateOnlyEdits(t *testing.T) {
	fakeOnly(t, "it kills the runner after the fake accepts a create")
	t.Parallel()
	for _, tc := range []struct {
		name, detail string
		edit         func(string) string
	}{
		{name: "ssh", detail: "The requested SSH users or keys differ", edit: func(config string) string {
			const beforeTimeouts = "\n  timeouts {"
			withSSH := strings.Replace(config, beforeTimeouts, "\n  ssh_access = ["+sshAdam+"]"+beforeTimeouts, 1)
			return string(hclwrite.Format([]byte(withSSH)))
		}},
		{name: "cluster-type", detail: "belongs to a different ClusterType", edit: func(config string) string {
			return strings.ReplaceAll(config, clusterTypeRef, strings.Replace(clusterTypeRef, "gpu-training", "cpu-general", 1))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			requireCreateOnlyClaimRefused(t, "acc-claim-edit-"+tc.name, tc.edit, tc.detail)
		})
	}
}

func requireCreateOnlyClaimRefused(t *testing.T, name string, edit func(string) string, detail string) {
	t.Helper()
	c := newCLIRun(t)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	recorder := newPipelineRecorder(t, endpoint)
	c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
	c.addEnv("TF_VAR_create_token", name)
	config := func(extra string) string {
		return claimTokenVariable + claimClusterConfig("test", name, createsSlowly, 2, claimTokenInput+extra)
	}
	c.write(config(""))
	gate := recorder.holdAcceptedWrite(t, http.MethodPost, clusterCollection)
	killClaimApply(t, c, gate.accepted, gate.release)
	requireNoManagedState(t, c)
	uid := fakeUID(t, clusterAPIPath(name))

	c.write(edit(config(claimEditedTags)))
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("apply with a create-only edit exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "apply with a create-only edit", out, "Cannot confirm a create-only setting", detail, "Nothing was changed or recorded in state")
	requireNoManagedState(t, c)
	requireClaimPlatform(t, name, uid, 2, "")

	c.write(config(claimEditedTags))
	requireEditedClaim(t, c, name, uid, 2, true)
	requireClaimPosts(t, recorder, http.StatusCreated)
}

func TestAccCreateToken_ClusterClaimAfterRunnerLossCanRetryRefusedUpdate(t *testing.T) {
	fakeOnly(t, "it refuses the first update during recovery")
	t.Parallel()
	const name = "acc-claim-cluster-update-retry"
	c := newCLIRun(t)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	recorder := newPipelineRecorder(t, endpoint)
	c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
	c.addEnv("TF_VAR_create_token", name)
	config := func(extra string) string {
		return claimTokenVariable + claimClusterConfig("test", name, createsSlowly, 2, claimTokenInput+extra)
	}
	c.write(config(""))
	gate := recorder.holdAcceptedWrite(t, http.MethodPost, clusterCollection)
	killClaimApply(t, c, gate.accepted, gate.release)
	api := clusterAPIPath(name)
	uid := fakeUID(t, api)
	c.write(config(claimEditedTags))
	requireRefusedClaimUpdate(t, c, recorder, api)
	requireClaimPlatform(t, name, uid, 2, "")
	requireEditedClaim(t, c, name, uid, 2, true)
	requireClaimPosts(t, recorder, http.StatusCreated)
}

func requireRefusedClaimUpdate(t *testing.T, c *cliRun, recorder *pipelineRecorder, api string) {
	t.Helper()
	clearFixture := recorder.interceptWrite(t, http.MethodPatch, api, http.StatusUnprocessableEntity)
	defer clearFixture()
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("apply with a refused PATCH exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "apply with a refused PATCH", out, "422", "No state was recorded. Apply again with the same create token or `adopt_uid`.")
	requireNoManagedState(t, c)
}

func TestAccCreateToken_ClusterClaimAfterRunnerLossRefusesLowerStorage(t *testing.T) {
	fakeOnly(t, "it changes the storage ceiling after the fake accepts a create")
	t.Parallel()
	const name = "acc-claim-lowered-storage"
	c := newCLIRun(t)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	recorder := newPipelineRecorder(t, endpoint)
	c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
	c.addEnv("TF_VAR_create_token", name)
	config := func(ceiling int) string {
		extra := claimTokenInput + fmt.Sprintf("  storage_ceiling_gib = %d\n", ceiling)
		return claimTokenVariable + claimClusterConfig("test", name, createsSlowly, 2, extra)
	}
	c.write(config(100))
	gate := recorder.holdAcceptedWrite(t, http.MethodPost, clusterCollection)
	killClaimApply(t, c, gate.accepted, gate.release)
	uid := fakeUID(t, clusterAPIPath(name))

	c.write(config(50))
	plan := c.must("plan")
	out, status := c.runCode("apply", "-auto-approve")
	if status != 1 {
		t.Fatalf("apply with a lower storage ceiling exited %d:\n%s", status, out)
	}
	mustSay(t, "storage refusal", out, "The storage ceiling can't be lowered")
	mustNotSay(t, "storage refusal", out, "Apply again with the same create token")
	mustSay(t, "recovery plan", plan, "This apply takes it over, because its create token matches.")
	requireNoManagedState(t, c)
	if got := fakeUID(t, clusterAPIPath(name)); got != uid {
		t.Fatalf("refused storage change changed UID from %q to %q", uid, got)
	}
	requireClaimPosts(t, recorder, http.StatusCreated)
}

func TestAccCreateToken_NetworkClaimAfterRunnerLossAppliesEdits(t *testing.T) {
	fakeOnly(t, "it kills the runner after the fake accepts a network create")
	t.Parallel()
	for _, tc := range []struct {
		name, old, new, attribute, value string
	}{
		{"network-tags", `team = "ml"`, `team = "ops"`, "tags", "ops"},
		{"network-display-name", `"original-name"`, `"edited-name"`, "displayName", "edited-name"},
		{"network-description", `"original-description"`, `"edited-description"`, "description", "edited-description"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, recorder, config, api, uid := lostNetworkClaim(t, tc.name)
			c.write(strings.Replace(config, tc.old, tc.new, 1))
			c.must("apply", "-auto-approve")
			requireNetworkClaim(t, c, recorder, api, uid)
			if tc.attribute == "tags" {
				if got := fakeTags(t, api)["team"]; got != tc.value {
					t.Errorf("team tag = %q, want %q", got, tc.value)
				}
			} else {
				assertClaimedNetworkMetadata(t, api, tc.attribute, tc.value)
			}
		})
	}
}

func TestAccCreateToken_NetworkClaimAfterRunnerLossRefusesFabricEdits(t *testing.T) {
	fakeOnly(t, "it kills the runner after the fake accepts a network create")
	t.Parallel()
	c, recorder, config, api, uid := lostNetworkClaim(t, "network-fabric")
	edit := strings.Replace(config, `team = "ml"`, `team = "ops"`, 1)
	c.write(strings.Replace(edit, `9000`, `8000`, 1))
	plan := c.must("plan")
	mustSay(t, "plan with a matching network token", plan, "exists from an earlier apply", "This apply takes it over", "`evpn`, `infiniband` or `nvlink`")
	mark := recorder.mark()
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("apply with a fabric edit exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "apply with a fabric edit", out, "Cannot confirm a create-only setting on the claimed network", "Nothing was changed or recorded in state")
	requireNoManagedState(t, c)
	for _, row := range recorder.snapshot()[mark:] {
		if row.method == http.MethodPatch && row.path == api {
			t.Fatal("the provider tried to update metadata before refusing the fabric change")
		}
	}
	c.write(edit)
	c.must("apply", "-auto-approve")
	requireNetworkClaim(t, c, recorder, api, uid)
}

func TestAccCreateToken_NetworkClaimAfterRunnerLossCanRetryRefusedUpdate(t *testing.T) {
	fakeOnly(t, "it refuses the first update during recovery")
	t.Parallel()
	c, recorder, config, api, uid := lostNetworkClaim(t, "network-update-retry")
	c.write(strings.Replace(config, `team = "ml"`, `team = "ops"`, 1))
	requireRefusedClaimUpdate(t, c, recorder, api)
	if got := fakeTags(t, api)["team"]; got != "ml" {
		t.Fatalf("refused PATCH changed the team tag to %q", got)
	}
	c.must("apply", "-auto-approve")
	requireNetworkClaim(t, c, recorder, api, uid)
	if got := fakeTags(t, api)["team"]; got != "ops" {
		t.Errorf("retried PATCH did not set the team tag, got %q", got)
	}
}

func lostNetworkClaim(t *testing.T, suffix string) (*cliRun, *pipelineRecorder, string, string, string) {
	t.Helper()
	name := "acc-claim-" + suffix
	collection := fmt.Sprintf("/v1/regions/%s/projects/%s/networking/networks", accRegion, accProject)
	api := collection + "/" + name
	c := newCLIRun(t)
	t.Cleanup(func() { deleteFakeFixture(t, api) })
	recorder := newPipelineRecorder(t, endpoint)
	c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
	c.addEnv("TF_VAR_create_token", name)
	config := claimTokenVariable + strings.Replace(evpnConfig(name, "original-name"), "  display_name", claimTokenInput+`  description = "original-description"`+"\n  display_name", 1)
	config = string(hclwrite.Format([]byte(config)))
	c.write(config)
	gate := recorder.holdAcceptedWrite(t, http.MethodPost, collection)
	killClaimApply(t, c, gate.accepted, gate.release)
	requireNoManagedState(t, c)
	return c, recorder, config, api, fakeUID(t, api)
}

func requireNetworkClaim(t *testing.T, c *cliRun, recorder *pipelineRecorder, api, uid string) {
	t.Helper()
	if got := c.heldUID(networkAddr); got != uid {
		t.Errorf("state holds network UID %q, want %q", got, uid)
	}
	if got := fakeUID(t, api); got != uid {
		t.Errorf("platform network UID = %q, want %q", got, uid)
	}
	if got := fakeTags(t, api)[createTokenKey]; got != api[strings.LastIndexByte(api, '/')+1:] {
		t.Error("the platform's create token changed")
	}
	var statuses []int
	for _, row := range recorder.snapshot() {
		if row.method == http.MethodPost && row.path == api[:strings.LastIndexByte(api, '/')] {
			statuses = append(statuses, row.status)
		}
	}
	if !slices.Equal(statuses, []int{http.StatusCreated}) {
		t.Fatalf("network POST statuses = %v, want [201]", statuses)
	}
	c.must("plan", "-detailed-exitcode")
}

func assertClaimedNetworkMetadata(t *testing.T, api, attr, want string) {
	t.Helper()
	status, body, err := readFakeStore(api)
	if err != nil || status != http.StatusOK {
		t.Fatalf("reading network: HTTP %d %v", status, err)
	}
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got[attr] != want {
		t.Errorf("network %s = %v, want %q", attr, got[attr], want)
	}
}

func killClaimApply(t *testing.T, c *cliRun, ready <-chan struct{}, release chan<- struct{}, flags ...string) {
	t.Helper()
	defer close(release)
	args := append([]string{"apply", "-auto-approve", "-no-color"}, flags...)
	out, err := c.runWithCoreFirstInterruption(c.signalAfterCoreFirst(ready, func(cmd *exec.Cmd, coreExited <-chan struct{}) {
		killInterruptedReplacementCoreFirst(t, cmd, coreExited, nil)
	}), args...)
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("waiting for interrupted apply: %v\n%s", err, out)
	}
	status, ok := exit.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatalf("interrupted apply status = %v, want SIGKILL:\n%s", status, out)
	}
}

func requireEditedClaim(t *testing.T, c *cliRun, name, uid string, workers int, editedTags bool) {
	t.Helper()
	out := c.must("apply", "-auto-approve")
	mustSay(t, "retry apply", out, "its create token matches")
	assertClusterInstance(t, c, uid, "active", false)
	team := ""
	if editedTags {
		team = "edited"
	}
	requireClaimPlatform(t, name, uid, workers, team)
	c.must("plan", "-detailed-exitcode")
}

func requireClaimPlatform(t *testing.T, name, uid string, workers int, team string) {
	t.Helper()
	status, body, err := readFakeStore(clusterAPIPath(name))
	if err != nil || status != http.StatusOK {
		t.Fatalf("reading %s: %d %v", name, status, err)
	}
	var cluster pipelineCluster
	if err := json.Unmarshal(body, &cluster); err != nil {
		t.Fatal(err)
	}
	if got := cluster.nodesIn(accWorkerPool); cluster.UID != uid || got != workers || cluster.Tags["team"] != team {
		t.Fatalf("%s has UID %q, %d workers and team tag %q, want %q, %d and %q",
			name, cluster.UID, got, cluster.Tags["team"], uid, workers, team)
	}
}

func requireClaimPosts(t *testing.T, recorder *pipelineRecorder, want ...int) {
	t.Helper()
	var statuses []int
	for _, row := range recorder.snapshot() {
		if row.method == http.MethodPost && row.path == clusterCollection {
			statuses = append(statuses, row.status)
		}
	}
	if !slices.Equal(statuses, want) {
		t.Fatalf("create POST statuses = %v, want %v", statuses, want)
	}
}

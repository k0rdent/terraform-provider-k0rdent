package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func TestAccCluster_TwoSavedPlans(t *testing.T) {
	fakeOnly(t, "it holds a scale operation open on the fake")
	t.Parallel()
	t.Run("disjoint", func(t *testing.T) {
		const name = "acc-saved-plans-disjoint"
		a, b, uid := savedPlanCluster(t, name)
		path := clusterAPIPath(name)
		// The fake won't settle an updating cluster until the marker is removed.
		setSavedPlanDisplay(t, path, neverSettles)
		a.write(savedPlanConfig(name, neverSettles, "base", 3))
		b.write(savedPlanConfig(name, neverSettles, "edited", 2))
		a.must("plan", "-out=scale.tfplan")
		b.must("plan", "-out=metadata.tfplan")

		started := make(chan struct{}, 1)
		proxyCluster(t, a, func(resp *http.Response) error {
			if resp.Request.Method == http.MethodPost && resp.Request.URL.Path == path+"/scale" && resp.StatusCode == http.StatusOK {
				select {
				case started <- struct{}{}:
				default:
				}
			}
			return nil
		})
		scales := countRequests(t, http.MethodPost, path+"/scale")
		patches := countRequests(t, http.MethodPatch, path)
		finished := make(chan struct{})
		var output []byte
		var applyErr error
		go func() {
			defer close(finished)
			output, applyErr = a.command("apply", "-no-color", "scale.tfplan").CombinedOutput()
		}()
		released := false
		defer func() {
			if !released {
				if err := patchFake(path, `{"displayName":"acceptance"}`); err != nil {
					t.Error(err)
				}
			}
			<-finished
		}()
		select {
		case <-started:
		case <-finished:
			t.Fatalf("scale exited before acceptance: %v\n%s", applyErr, output)
		case <-time.After(20 * time.Second):
			t.Fatal("scale did not reach the fake")
		}

		checkFakeStateNow(t, name, "updating")
		t.Log("scale accepted and held")
		t.Log(b.must("apply", "metadata.tfplan"))
		checkFakeStateNow(t, name, "updating")
		select {
		case <-finished:
			t.Fatalf("scale exited while held: %v\n%s", applyErr, output)
		default:
		}
		checkSavedPlanCluster(t, b, uid, "edited", 2)
		scales(1)
		patches(1)

		t.Log("metadata applied before scale release")
		setSavedPlanDisplay(t, path, "acceptance")
		released = true
		<-finished
		if applyErr != nil {
			t.Fatalf("scale apply: %v\n%s", applyErr, output)
		}
		t.Log(string(output))
		checkSavedPlanCluster(t, a, uid, "base", 3)
		checkFakeStateNow(t, name, "active")

		// Apply returned each saved plan's values. A later refresh exposes
		// the other writer's change in each state.
		patches = countRequests(t, http.MethodPatch, path)
		for _, c := range []*cliRun{a, b} {
			c.write(savedPlanConfig(name, "acceptance", "edited", 3))
			c.must("plan", "-refresh-only")
			c.must("apply", "-refresh-only", "-auto-approve")
			checkSavedPlanCluster(t, c, uid, "edited", 3)
			if out, code := c.runCode("plan", "-detailed-exitcode"); code != 0 {
				t.Fatalf("converged plan exited %d:\n%s", code, out)
			}
		}
		scales(1)
		patches(0)
	})
	t.Run("imported during a scale", checkImportDuringScale)
	t.Run("overlapping description", func(t *testing.T) {
		checkOverlappingClusterPlans(t, "acc-saved-plans-description", http.MethodPatch, "",
			savedPlanChange{"first", 2}, savedPlanChange{"second", 2}, "description")
	})
	t.Run("overlapping scale", func(t *testing.T) {
		checkOverlappingClusterPlans(t, "acc-saved-plans-scale", http.MethodPost, "/scale",
			savedPlanChange{"base", 3}, savedPlanChange{"base", 4}, accWorkerPool)
	})
	t.Run("independently added pool", checkSavedPlanPoolAddition)
}

// Another configuration, which leaves the pools out, imports the cluster and
// changes its description in one apply while the first one scales it.
func checkImportDuringScale(t *testing.T) {
	t.Helper()
	const name = "acc-import-during-scale"
	path := clusterAPIPath(name)
	a, b := newCLIRun(t), newCLIRun(t)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	b.addEnv(provider.EnvVar("CLIENT_ID"), fakeProjectCredential.clientID)
	b.addEnv(provider.EnvVar("CLIENT_SECRET"), fakeProjectCredential.clientSecret)
	a.write(savedPlanConfig(name, "acceptance", "base", 2))
	a.must("apply", "-auto-approve")
	uid := fakeUID(t, path)
	setSavedPlanDisplay(t, path, neverSettles)
	a.write(savedPlanConfig(name, neverSettles, "base", 3))
	b.write(fmt.Sprintf(`
import {
  to = %s
  id = %q
}

resource %q "test" {
  id           = %q
  cluster_type = %q
  display_name = %q
  description  = "edited"
}
`, clusterAddr, name, clusterType, name, clusterTypeRef, neverSettles))

	scales := countRequests(t, http.MethodPost, path+"/scale")
	patches := countRequests(t, http.MethodPatch, path)
	started, finished := make(chan struct{}, 1), make(chan struct{})
	proxyCluster(t, a, func(resp *http.Response) error {
		if resp.Request.Method == http.MethodPost && resp.Request.URL.Path == path+"/scale" && resp.StatusCode == http.StatusOK {
			started <- struct{}{}
		}
		return nil
	})
	var output []byte
	var applyErr error
	go func() {
		defer close(finished)
		output, applyErr = a.command("apply", "-no-color", "-auto-approve").CombinedOutput()
	}()
	select {
	case <-started:
	case <-finished:
		t.Fatalf("scale exited before acceptance: %v\n%s", applyErr, output)
	}
	checkFakeStateNow(t, name, "updating")
	out, code := b.runCode("apply", "-auto-approve")
	checkFakeStateNow(t, name, "updating")
	patches(1)
	setSavedPlanDisplay(t, path, "acceptance")
	<-finished
	t.Logf("import and edit exited %d:\n%s\nscale: %v\n%s", code, out, applyErr, output)
	if code != 0 || applyErr != nil {
		t.Fatal("both applies must succeed")
	}
	scales(1)
	checkSavedPlanCluster(t, a, uid, "base", 3)
	a.write(savedPlanConfig(name, "acceptance", "edited", 3))
	a.must("apply", "-refresh-only", "-auto-approve")
	if out, code := a.runCode("plan", "-detailed-exitcode"); code != 0 {
		t.Fatalf("converged plan exited %d:\n%s", code, out)
	}
}

func checkSavedPlanPoolAddition(t *testing.T) {
	t.Helper()
	const name = "acc-saved-plans-add-pool"
	const gpu = "gpu-workers"
	path := clusterAPIPath(name)
	a, b := newCLIRun(t), newCLIRun(t)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	b.addEnv(provider.EnvVar("CLIENT_ID"), fakeProjectCredential.clientID)
	b.addEnv(provider.EnvVar("CLIENT_SECRET"), fakeProjectCredential.clientSecret)
	for _, c := range []*cliRun{a, b} {
		c.addEnv(provider.EnvVar("API_VERSION"), "1.4.0")
	}
	base := strings.NewReplacer(clusterTypeRef, "/v1/regions/"+accRegion+"/compute/cluster-types/mixed-cpu-gpu",
		`"`+accWorkerPool+`" =`, `"cpu-workers" =`).Replace(savedPlanConfig(name, "acceptance", "base", 2))
	withGPU := func(count int) string {
		return strings.Replace(base, "  node_pool = {\n", fmt.Sprintf("  node_pool = {\n    %q = { node_count = %d }\n", gpu, count), 1)
	}
	a.write(base)
	a.must("apply", "-auto-approve")
	uid := fakeUID(t, path)
	b.write(withGPU(5))
	b.must("import", clusterAddr, name)
	a.write(withGPU(2))
	a.must("plan", "-out=add.tfplan")
	b.must("plan", "-out=grow.tfplan")
	var saved struct {
		Changes []struct {
			Address string
			Change  struct {
				Before struct {
					Pools map[string]json.RawMessage `json:"node_pool"`
				}
			}
		} `json:"resource_changes"`
	}
	if err := json.Unmarshal([]byte(a.must("show", "-json", "add.tfplan")), &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved.Changes) != 1 || saved.Changes[0].Address != clusterAddr || len(saved.Changes[0].Change.Before.Pools) != 1 || saved.Changes[0].Change.Before.Pools["cpu-workers"] == nil {
		t.Fatal("the saved addition must have only cpu-workers in its prior state")
	}

	scales := countRequests(t, http.MethodPost, path+"/scale")
	patches := countRequests(t, http.MethodPatch, path)
	t.Log(b.must("apply", "grow.tfplan"))
	out, code := a.runCode("apply", "add.tfplan")
	t.Log(out)
	if code != 1 {
		t.Errorf("saved pool addition exited %d, want 1", code)
	}
	mustSay(t, "stale pool addition refusal", out, "changed since the plan", gpu, "Plan again")
	scales(1)
	patches(0)
	status, body, err := readFake(path)
	if err != nil || status != http.StatusOK {
		t.Fatalf("read cluster after apply: status %d, %v", status, err)
	}
	var live struct {
		UID       string
		NodePools []struct {
			ID        string
			NodeCount int
		}
	}
	if err := json.Unmarshal(body, &live); err != nil {
		t.Fatal(err)
	}
	for _, pool := range live.NodePools {
		if pool.ID == gpu {
			t.Logf("live cluster UID=%s %s=%d", live.UID, gpu, pool.NodeCount)
			if live.UID != uid || pool.NodeCount != 5 {
				t.Errorf("want the original cluster with %s=5", gpu)
			}
			return
		}
	}
	t.Fatalf("live cluster omitted %s", gpu)
}

func savedPlanCluster(t *testing.T, name string) (*cliRun, *cliRun, string) {
	t.Helper()
	a, b := newCLIRun(t), newCLIRun(t)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	b.addEnv(provider.EnvVar("CLIENT_ID"), fakeProjectCredential.clientID)
	b.addEnv(provider.EnvVar("CLIENT_SECRET"), fakeProjectCredential.clientSecret)
	for _, c := range []*cliRun{a, b} {
		c.write(savedPlanConfig(name, "acceptance", "base", 2))
	}
	a.must("apply", "-auto-approve")
	b.must("import", clusterAddr, name)
	b.must("apply", "-auto-approve")
	uid := fakeUID(t, clusterAPIPath(name))
	checkSavedPlanCluster(t, a, uid, "base", 2)
	checkSavedPlanCluster(t, b, uid, "base", 2)
	return a, b, uid
}

func savedPlanConfig(name, display, description string, count int) string {
	return strings.Replace(clusterConfig(name, count), `display_name = "acceptance"`,
		fmt.Sprintf(`display_name = %q
  description  = %q

  timeouts {
    update = "20s"
  }`, display, description), 1)
}

func setSavedPlanDisplay(t *testing.T, path, display string) {
	t.Helper()
	if err := patchFake(path, fmt.Sprintf(`{"displayName":%q}`, display)); err != nil {
		t.Fatal(err)
	}
}

type savedPlanChange struct {
	description string
	count       int
}

func checkOverlappingClusterPlans(t *testing.T, name, method, suffix string, first, second savedPlanChange, field string) {
	t.Helper()
	a, b, uid := savedPlanCluster(t, name)
	a.write(savedPlanConfig(name, "acceptance", first.description, first.count))
	b.write(savedPlanConfig(name, "acceptance", second.description, second.count))
	a.must("plan", "-out=first.tfplan")
	b.must("plan", "-out=second.tfplan")
	writes := countRequests(t, method, clusterAPIPath(name)+suffix)

	t.Log(a.must("apply", "first.tfplan"))
	out, code := b.runCode("apply", "second.tfplan")
	t.Log(out)
	if code != 1 {
		t.Errorf("overlapping apply exited %d, want 1", code)
	}
	mustSay(t, "stale plan refusal", out, "changed since the plan", field, "Plan again")
	writes(1)
	checkSavedPlanCluster(t, a, uid, first.description, first.count)
	for _, c := range []*cliRun{a, b} {
		c.write(savedPlanConfig(name, "acceptance", first.description, first.count))
		c.must("apply", "-refresh-only", "-auto-approve")
		checkSavedPlanCluster(t, c, uid, first.description, first.count)
	}
	writes(1)
}

func checkSavedPlanCluster(t *testing.T, c *cliRun, uid, description string, count int) {
	t.Helper()
	var got struct {
		Values struct {
			Root struct {
				Resources []struct {
					Values struct {
						UID, Description, State string
						Pools                   map[string]struct {
							Count int `json:"node_count"`
						} `json:"node_pool"`
					}
				}
			} `json:"root_module"`
		}
	}
	out := c.must("show", "-json")
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got.Values.Root.Resources) != 1 {
		t.Fatalf("cannot read saved cluster state: %v", err)
	}
	row := got.Values.Root.Resources[0].Values
	t.Logf("saved state UID=%s description=%q workers=%d state=%s", row.UID, row.Description, row.Pools[accWorkerPool].Count, row.State)
	if row.UID != uid || row.Description != description || row.Pools[accWorkerPool].Count != count {
		t.Errorf("want saved state UID=%s description=%q workers=%d", uid, description, count)
	}
}

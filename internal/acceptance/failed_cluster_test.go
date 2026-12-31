package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2/hclwrite"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// A cluster the platform reports `failed`, through the real CLI. Each one is
// made outside Terraform and imported, which is how state comes to hold a
// cluster that's `failed` without the create that failed it tainting it. The
// plan is an update with a warning that carries the platform's reason, and
// the apply waits through the provisional window: a cluster the watchdog
// failed comes back and the apply passes, and one whose hosts couldn't be
// reserved stays `failed` and the apply fails, saying how to replace it. A
// cluster a cancel left `failed` is TestAccCancelAction_StopsAnUpgradeAndKeepsTheCluster's,
// which plans nothing.
func TestAccCluster_FailedClusterPlansAnUpdateThatWaitsForIt(t *testing.T) {
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	for _, tc := range []struct {
		name, markers, reason string
		comesBack             bool
	}{
		{"acc-failed-watchdog", watchdogFails, "TIMEOUT", true},
		{"acc-failed-reserve", createFails, "RESERVATION_FAILED", false},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			c := newCLIRun(t)
			addr := clusterType + ".test"
			failedWithoutProof(t, c, tc.name, tc.markers)
			c.write(importedFailed(tc.name, tc.markers, ""))
			t.Cleanup(func() {
				if out, ok := c.run("destroy", "-auto-approve"); !ok {
					t.Errorf("the destroy of the failed cluster failed:\n%s", out)
				} else {
					mustSay(t, "the destroy", out, "1 destroyed")
				}
			})

			out, ok := c.run("import", addr, tc.name)
			if !ok {
				t.Fatalf("the import of the failed cluster failed:\n%s", out)
			}
			out, ok = c.run("plan")
			if !ok {
				t.Fatalf("the plan on the failed cluster was refused:\n%s", out)
			}
			mustSay(t, "the plan", out, fmt.Sprintf("Cluster %q is failed", tc.name), "reason "+tc.reason,
				"can still bring it back to `active`", "`terraform apply` waits up to "+provider.ProvisionalFailureWindow.String(),
				replaceAdvice, "1 to change")

			out, ok = c.run("apply", "-auto-approve")
			if tc.comesBack {
				if !ok {
					t.Fatalf("the apply failed on a cluster that came back:\n%s", out)
				}
				mustSay(t, "the apply", out, "1 changed")
				shown, _ := c.run("state", "show", addr)
				mustSay(t, "state", shown, `state = "active"`)
				out, ok = c.run("plan", "-detailed-exitcode")
				if !ok {
					t.Errorf("the plan after the cluster came back isn't empty:\n%s", out)
				}
				return
			}
			if ok {
				t.Fatalf("the apply passed on a cluster that's still failed:\n%s", out)
			}
			mustSay(t, "the apply", out, "The cluster is still failed", "didn't return to `active`",
				"Nothing was deleted", replaceAdvice, tc.reason)
			shown, _ := c.run("state", "show", addr)
			mustSay(t, "state", shown, `state = "failed"`)
		})
	}
}

// importedFailed is the configuration that matches a cluster failedOutside
// made, every node pool the import reads included, so the only change a plan
// can have is the wait.
func importedFailed(name, markers, extra string) string {
	config := fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  display_name = %q
  node_pool = {
    "control-plane" = { node_count = 1 }
    "`+accWorkerPool+`"   = { node_count = 2 }
  }
%s}
`, clusterType, name, clusterTypeRef, markers, extra)
	return string(hclwrite.Format([]byte(config)))
}

// A cluster kept with `on_failed = "keep"`, such as one whose upgrade
// failed, warns on every plan and plans nothing, so its applies pass. Setting
// `on_failed` back to `wait` plans the wait again.
func TestAccCluster_FailedClusterKeptPlansNothing(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const name = "acc-failed-kept"
	c := newCLIRun(t)
	addr := clusterType + ".test"
	failedWithoutProof(t, c, name, createFails)
	c.write(importedFailed(name, createFails, "  on_failed = \"keep\"\n"))
	t.Cleanup(func() {
		if out, ok := c.run("destroy", "-auto-approve"); !ok {
			t.Errorf("the destroy of the kept cluster failed:\n%s", out)
		}
	})
	if out, ok := c.run("import", addr, name); !ok {
		t.Fatalf("the import of the failed cluster failed:\n%s", out)
	}
	// The import records `on_failed` as null, so the first apply records
	// `keep`, sending nothing and waiting for nothing.
	out, ok := c.run("apply", "-auto-approve")
	if !ok {
		t.Fatalf("the apply that records on_failed failed:\n%s", out)
	}
	mustSay(t, "the apply", out, "`on_failed` is `keep`, so no recovery is planned", "1 changed")
	out, ok = c.run("plan", "-detailed-exitcode")
	if !ok {
		t.Fatalf("the plan on the kept cluster isn't empty:\n%s", out)
	}
	mustSay(t, "the plan", out, fmt.Sprintf("Cluster %q is failed", name), "reason RESERVATION_FAILED",
		"`on_failed` is `keep`", "No changes")

	c.write(importedFailed(name, createFails, "  on_failed = \"wait\"\n"))
	out, ok = c.run("plan")
	if !ok {
		t.Fatalf("the plan back to wait was refused:\n%s", out)
	}
	mustSay(t, "the plan back to wait", out, "can still bring it back to `active`", "1 to change")
}

// failedWithoutProof runs failedOutside with no operation stages, so the
// provider can't confirm that creation failed. With that evidence, the first
// plan after the recovery window would replace the cluster, making the result
// depend on test timing.
func failedWithoutProof(t *testing.T, c *cliRun, name, markers string) {
	t.Helper()
	failedOutside(t, name, markers)
	proxyCluster(t, c, func(resp *http.Response) error {
		return editClusterRead(resp, clusterAPIPath(name), func(row map[string]any) int {
			if op, ok := row["operation"].(map[string]any); ok {
				delete(op, "stages")
			}
			return http.StatusOK
		})
	})
}

// failedOutside creates a cluster past the provider and reads it until the
// fake reports it `failed`.
func failedOutside(t *testing.T, name, markers string) {
	t.Helper()
	skipOnFakeMarker(t, realAPI, "the cluster it makes out of band", markers)
	if err := postFake("/v1/regions/"+accRegion+"/projects/"+accProject+"/compute/clusters", fmt.Sprintf(
		`{"id":%q,"clusterType":%q,"displayName":%q,"nodePools":[{"id":"`+accWorkerPool+`","nodeCount":2}]}`,
		name, clusterTypeRef, markers)); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		status, body, err := readFake(clusterAPIPath(name))
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			State string `json:"state"`
		}
		if status != http.StatusOK || json.Unmarshal(body, &got) != nil {
			t.Fatalf("reading %s answered %d: %s", name, status, body)
		}
		if got.State == "failed" {
			return
		}
	}
	t.Fatalf("%s never read failed", name)
}

// replaceAdvice is how a failed cluster's warning and errors say to create
// it again. A cluster without the provider's create token, such as an
// imported one, plans the replacement only with `allow_replace`.
var replaceAdvice = "set `allow_replace = true` on this resource, run `terraform apply -replace='<address>'` " +
	"with this resource's address, such as " + clusterType + ".example, then remove `allow_replace`"

// watchdogFails is the fake's marker for a cluster whose create the watchdog
// fails, and which comes back `active` on its own a few reads later.
const watchdogFails = "fake-watchdog-fails"

// A cluster read `failed` when the apply's wait for it times out is reported
// as failed, with the platform's reason, not as still being created. The wait
// is shorter than the provisional window, so it stops while the cluster is
// `failed`. Three ways in, through the real CLI:
//
//   - the create: the platform fails it while the create waits
//   - failed before the wait: imported `failed`, so the apply waits for it
//   - failed during the wait: imported `creating`, and the platform fails it
//     while the apply waits for the create to finish
//
// Each apply fails and deletes nothing. Its advice, followed for each one, an
// imported cluster too, replaces the cluster and plans empty once
// `allow_replace` is taken out again, and `terraform destroy` removes it.
func TestAccCluster_FailedWhenItsWaitTimesOutIsReportedFailed(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const short = "  timeouts {\n    create = \"1s\"\n  }\n"
	for _, tc := range []struct {
		name, markers string
		want          []string
		// imported makes the cluster outside Terraform and imports it. reads
		// then advances the fake's create by that many reads before the
		// import, so the platform fails it during the apply's wait. Zero
		// imports it once it's `failed`. The fake fails a slow create on its
		// 30th read. 24, and the one creatingOutside checks with, leave 5: the
		// import and the refresh take 2, and the wait's third read fails it.
		imported bool
		reads    int
	}{
		{name: "acc-failed-create-wait", markers: createFails,
			want: []string{"The cluster did not become active", "This cluster wasn't deleted", "To keep the cluster, set `on_failed = \"keep\"` and run `terraform untaint '<address>'` before applying", "terraform destroy", "At the last read"}},
		// The window counts from the failure's completion, so a failure the
		// import already found may be past it, or still inside it, when the
		// apply's 1s timeout ends. Either way it's still failed.
		{name: "acc-failed-before-wait", markers: createFails, imported: true,
			want: []string{"The cluster is still failed", "Nothing was deleted", "terraform destroy"}},
		{name: "acc-failed-during-wait", markers: createsSlowly + " " + createFails, imported: true, reads: 24,
			want: []string{"The cluster's create failed", "Nothing was deleted", "At the last read"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			addr := clusterType + ".test"
			t.Cleanup(func() { removeFromFake(t, tc.name) })
			switch {
			case !tc.imported:
			case tc.reads == 0:
				failedWithoutProof(t, c, tc.name, tc.markers)
			default:
				creatingOutside(t, tc.name, tc.markers, tc.reads)
			}
			c.write(importedFailed(tc.name, tc.markers, short))
			if tc.imported {
				if out, ok := c.run("import", addr, tc.name); !ok {
					t.Fatalf("the import failed:\n%s", out)
				}
			}

			out, ok := c.run("apply", "-auto-approve")
			if ok {
				t.Fatalf("the apply passed on a cluster that's failed:\n%s", out)
			}
			mustSay(t, "the apply", out, append(tc.want, "reason RESERVATION_FAILED")...)
			if tc.imported {
				mustSay(t, "the apply", out, replaceAdvice)
			}
			if strings.Contains(out, "is still being created") {
				t.Errorf("the apply calls a failed cluster still being created:\n%s", out)
			}
			checkFakeStateNow(t, tc.name, "failed")

			c.write(importedFailed(tc.name, tc.markers, short+"  allow_replace = true\n"))
			out, ok = c.run("plan", "-replace="+addr)
			if !ok {
				t.Fatalf("the plan with -replace was refused:\n%s", out)
			}
			mustSay(t, "the plan with -replace", out, "1 to add, 0 to change, 1 to destroy")

			// The rest of the advice, with a name that doesn't fail the new
			// cluster: the replacement, then `allow_replace` taken out again.
			c.write(importedFailed(tc.name, "replaced", "  allow_replace = true\n"))
			if out, ok = c.run("apply", "-auto-approve", "-replace="+addr); !ok {
				t.Fatalf("the replacement failed:\n%s", out)
			}
			c.write(importedFailed(tc.name, "replaced", ""))
			if out, ok = c.run("apply", "-auto-approve"); !ok {
				t.Fatalf("the apply that removes allow_replace failed:\n%s", out)
			}
			var code int
			if out, code = c.runCode("plan", "-detailed-exitcode"); code != 0 {
				t.Errorf("the plan after the replacement exited %d, want 0:\n%s", code, out)
			}
			out, ok = c.run("destroy", "-auto-approve")
			if !ok {
				t.Fatalf("the destroy of the failed cluster failed:\n%s", out)
			}
			mustSay(t, "the destroy", out, "1 destroyed")
		})
	}
}

// creatingOutside creates a cluster past the provider and reads it reads
// times, which moves a create marked createsSlowly that much closer to
// settling. It fails the test if the cluster isn't still `creating`.
func creatingOutside(t *testing.T, name, markers string, reads int) {
	t.Helper()
	skipOnFakeMarker(t, realAPI, "the cluster it makes out of band", markers)
	if err := postFake("/v1/regions/"+accRegion+"/projects/"+accProject+"/compute/clusters", fmt.Sprintf(
		`{"id":%q,"clusterType":%q,"displayName":%q,"nodePools":[{"id":"`+accWorkerPool+`","nodeCount":2}]}`,
		name, clusterTypeRef, markers)); err != nil {
		t.Fatal(err)
	}
	for range reads {
		if _, _, err := readFake(clusterAPIPath(name)); err != nil {
			t.Fatal(err)
		}
	}
	checkFakeStateNow(t, name, "creating")
}

// A cluster imported `failed`, under a configuration that names only some of
// its pools, is waited on by the apply, as the plan's warning says, though
// the apply sends nothing for the pools it leaves out. It's still `failed`
// after the window, so the apply fails and deletes nothing.
func TestAccCluster_NarrowedPoolOnAFailedClusterWaitsAsThePlanSays(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const name = "acc-failed-narrowed-pools"
	c := newCLIRun(t)
	addr := clusterType + ".test"
	t.Cleanup(func() { removeFromFake(t, name) })
	failedWithoutProof(t, c, name, createFails)
	c.write(fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  display_name = %q
  node_pool = {
    "`+accWorkerPool+`" = { node_count = 2 }
  }
}
`, clusterType, name, clusterTypeRef, createFails))
	if out, ok := c.run("import", addr, name); !ok {
		t.Fatalf("the import failed:\n%s", out)
	}
	out, ok := c.run("apply", "-auto-approve")
	if ok {
		t.Fatalf("the apply passed on a cluster that stays failed:\n%s", out)
	}
	mustSay(t, "the apply", out, "`terraform apply` waits up to", "The cluster is still failed",
		"Nothing was deleted")
	checkFakeStateNow(t, name, "failed")
}

// An update whose only change is provider-side, such as `cluster_type` pinned
// to the version the cluster is already bound to, sends the platform nothing.
// On a `failed` cluster the plan's warning promises the apply waits for it to
// to `active` on its own. The apply waits as a resume does, under the
// create's timeout: the fake never brings this one back, so after the
// provisional window the apply fails and deletes nothing. A changed
// `on_destroy_busy` still records its value and doesn't wait, which is how a
// destroy is told to stop waiting.
func TestAccCluster_ProviderSettingsOnlyOnAFailedClusterWaitsAsThePlanSays(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const name = "acc-failed-provider-settings"
	c := newCLIRun(t)
	addr := clusterType + ".test"
	t.Cleanup(func() { removeFromFake(t, name) })
	failedWithoutProof(t, c, name, createFails)
	c.write(fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  display_name = %q
  node_pool = {
    "control-plane" = { node_count = 1 }
    "`+accWorkerPool+`"   = { node_count = 2 }
  }
  timeouts {
    update = "2s"
  }
}
`, clusterType, name, clusterTypeRef+"/versions/33333333-3333-3333-3333-333333333333", createFails))
	if out, ok := c.run("import", addr, name); !ok {
		t.Fatalf("the import failed:\n%s", out)
	}
	out, ok := c.run("apply", "-auto-approve")
	if ok {
		t.Fatalf("the apply passed on a cluster that stays failed:\n%s", out)
	}
	mustSay(t, "the apply", out, "`terraform apply` waits up to", "The cluster is still failed",
		"Nothing was deleted", "waits up to 2s")
	checkFakeStateNow(t, name, "failed")

	// The way out of a wait: changing `on_destroy_busy` alone records the
	// value and returns without waiting, as the destroy advice says.
	c.write(fmt.Sprintf(`
resource %q "test" {
  id              = %q
  cluster_type    = %q
  display_name    = %q
  on_destroy_busy = "cancel"
  node_pool = {
    "control-plane" = { node_count = 1 }
    "`+accWorkerPool+`"   = { node_count = 2 }
  }
  timeouts {
    update = "2s"
  }
}
`, clusterType, name, clusterTypeRef+"/versions/33333333-3333-3333-3333-333333333333", createFails))
	// Save the plan so the refresh reads don't count against the apply.
	const planFile = "cancel.tfplan"
	if out, ok = c.run("plan", "-out", planFile); !ok {
		t.Fatalf("the plan that changes on_destroy_busy failed:\n%s", out)
	}
	path := clusterAPIPath(name)
	before, err := fakeServed(http.MethodGet, path)
	if err != nil {
		t.Fatal(err)
	}
	out, ok = c.run("apply", planFile)
	after, err := fakeServed(http.MethodGet, path)
	if err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Errorf("the apply read the failed cluster %d times, want no reads:\n%s", after-before, out)
	}
	if !ok {
		t.Fatalf("the apply that changes on_destroy_busy failed:\n%s", out)
	}
	shown, _ := c.run("state", "show", addr)
	mustSay(t, "state", shown, `state = "failed"`, `on_destroy_busy = "cancel"`)
}

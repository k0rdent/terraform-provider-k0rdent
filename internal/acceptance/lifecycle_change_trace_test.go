package acceptance

import (
	"net/http"
	"strings"
	"sync/atomic"
)

func traceFailedCluster(tr *lifecycleTrace, name string) {
	tr.t.Cleanup(func() { cancelAndRemoveFromFake(tr.t, name) })
	tr.config("create settles failed and is kept", importedFailed(name, createFails, keepCreate))
	tr.expect(0, "apply", "-auto-approve")
}

func traceStaleDelete(tr *lifecycleTrace, change string, loseDelete bool) {
	name := "lc-" + tr.name
	path := clusterAPIPath(name)
	traceFailedCluster(tr, name)
	tr.expect(0, "plan", "-out=retry.tfplan")

	var sent atomic.Bool
	if loseDelete {
		tr.setIntercept(func(r *http.Request) func(http.ResponseWriter, *http.Request) {
			if r.Method != http.MethodDelete || r.URL.Path != path || !sent.CompareAndSwap(false, true) {
				return nil
			}
			return func(w http.ResponseWriter, _ *http.Request) {
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					tr.t.Error(err)
					return
				}
				if err := conn.Close(); err != nil {
					tr.t.Error(err)
				}
			}
		})
		tr.note("disconnect the first DELETE, then change %s", change)
	} else {
		sent.Store(true)
		tr.note("change %s after saving the replacement plan", change)
	}
	tr.setEdit(func(resp *http.Response) error {
		return editClusterRead(resp, path, func(row map[string]any) int {
			if sent.Load() {
				changeFailedCluster(row, change)
			}
			return http.StatusOK
		})
	})
	tr.expect(1, "apply", "retry.tfplan")
	tr.setIntercept(nil)
	tr.setEdit(nil)
	tr.expect(0, "destroy", "-auto-approve")
}

func traceSavedDestroy(tr *lifecycleTrace) {
	name := "lc-" + tr.name
	path := clusterAPIPath(name)
	traceFailedCluster(tr, name)
	tr.expect(0, "plan", "-destroy", "-out=destroy.tfplan")
	tr.note("the held cluster reads active after the destroy plan")
	tr.setEdit(func(resp *http.Response) error {
		return editClusterRead(resp, path, func(row map[string]any) int {
			if row["state"] == "failed" {
				changeFailedCluster(row, "active")
			}
			return http.StatusOK
		})
	})
	tr.expect(0, "apply", "destroy.tfplan")
}

func traceMixedResume(tr *lifecycleTrace) {
	name := "lc-" + tr.name
	path := clusterAPIPath(name)
	tr.t.Cleanup(func() { cancelAndRemoveFromFake(tr.t, name) })
	tr.config("kept cluster still creating", timeoutConfig(name, "1s", true))
	tr.expect(1, "apply", "-auto-approve")
	config := strings.Replace(timeoutConfig(name, "1s", true), createsSlowly, "planned name", 1)
	tr.config("the next plan waits and includes metadata", config)
	tr.expect(0, "plan", "-out=mixed.tfplan")
	awaitFakeState(tr.t, path, "active")

	var reads atomic.Int32
	tr.note("preflight reads creating, the wait reads active, and GET four refuses confirmation")
	tr.setEdit(func(resp *http.Response) error {
		return editClusterRead(resp, path, func(row map[string]any) int {
			switch reads.Add(1) {
			case 1:
				row["state"] = "creating"
			case 4:
				return http.StatusInternalServerError
			}
			return http.StatusOK
		})
	})
	tr.expect(1, "apply", "mixed.tfplan")
	tr.setEdit(nil)
	tr.expect(0, "destroy", "-auto-approve")
}

func tracePartialChange(tr *lifecycleTrace) {
	name := "lc-" + tr.name
	path := clusterAPIPath(name)
	tr.t.Cleanup(func() { cancelAndRemoveFromFake(tr.t, name) })
	tr.config("active cluster", importedFailed(name, "observed", ""))
	tr.expect(0, "apply", "-auto-approve")
	tr.config("new metadata", importedFailed(name, "planned", ""))
	tr.expect(0, "plan", "-out=metadata.tfplan")

	var patched, rejected atomic.Bool
	tr.note("after accepting the metadata PATCH, refuse the next confirming read")
	tr.setEdit(func(resp *http.Response) error {
		if resp.Request.Method == http.MethodPatch && resp.Request.URL.Path == path && resp.StatusCode < 300 {
			patched.Store(true)
		}
		return editClusterRead(resp, path, func(_ map[string]any) int {
			if patched.Load() && rejected.CompareAndSwap(false, true) {
				return http.StatusForbidden
			}
			return http.StatusOK
		})
	})
	tr.expect(1, "apply", "metadata.tfplan")
	tr.setEdit(nil)
	tr.expect(0, "destroy", "-auto-approve")
}

func lifecycleOtherType(config string) string {
	config = strings.Replace(config, clusterTypeRef, "/v1/regions/us-texas-1/compute/cluster-types/cpu-general", 1)
	// Keep this fixture focused on the replacement guard. Use the pool
	// declared by cpu-general so the opted-in replacement can plan.
	config = strings.Replace(config, "    \"control-plane\" = { node_count = 1 }\n", "", 1)
	return strings.Replace(config, `"`+accWorkerPool+`"   =`, "workers =", 1)
}

func traceGuardTypeChange(tr *lifecycleTrace) {
	const name = "lc-guard"
	tr.t.Cleanup(func() { cancelAndRemoveFromFake(tr.t, name) })
	initial := versionedCluster(name, clusterTypeV2, "guard", 2, 100)
	tr.config("start at the earlier available version", initial)
	tr.expect(0, "apply", "-auto-approve")
	tr.config("upgrade within the same cluster type", versionedCluster(name, versionThree, "guard", 2, 100))
	tr.expect(0, "plan", "-out=upgrade.tfplan")
	tr.expect(0, "apply", "upgrade.tfplan")

	plain := importedFailed(name, "guard", "")
	tr.config("other cluster type", lifecycleOtherType(plain))
	tr.expect(1, "plan", "-out=refused.tfplan")
	tr.config("different cluster ID", strings.Replace(plain, name, name+"-new-id", 1))
	tr.expect(1, "plan", "-out=id-refused.tfplan")
	tr.config("type change with opt-in", lifecycleOtherType(importedFailed(name, "guard", "  allow_replace = true\n")))
	tr.expect(0, "plan", "-out=allowed.tfplan")
	tr.config("restore the current binding", versionedCluster(name, versionThree, "guard", 2, 100))
	tr.expect(0, "destroy", "-auto-approve")
}

func traceGuardFailed(tr *lifecycleTrace) {
	name := "lc-" + tr.name
	traceFailedCluster(tr, name)
	tr.expect(0, "plan", "-out=failed.tfplan")
	tr.config("failed create plus a cluster type change", lifecycleOtherType(importedFailed(name, createFails, keepCreate)))
	tr.expect(1, "plan", "-out=refused.tfplan")
	tr.config("failed create plus an opted-in type change",
		lifecycleOtherType(importedFailed(name, createFails, keepCreate+"  allow_replace = true\n")))
	tr.expect(0, "plan", "-out=allowed.tfplan")
}

func traceGuardImport(tr *lifecycleTrace) {
	name := "lc-" + tr.name
	seedCluster(tr.t, clusterCollection, name, "observed", "", "active")
	tr.config("import the existing cluster", importedFailed(name, "observed", ""))
	tr.expect(0, "import", clusterType+".test", accRegion+"/"+accProject+"/"+name)
	tr.expect(0, "plan", "-out=imported.tfplan")
	tr.config("type and opt-in both unknown", strings.ReplaceAll(importedFailed(name, "observed",
		"  allow_replace = terraform_data.pending.output.allow\n"), `"`+clusterTypeRef+`"`, "terraform_data.pending.output.kind")+`
resource "terraform_data" "pending" {
  input = { kind = "`+clusterTypeRef+`", allow = true }
}
`)
	tr.expect(0, "plan", "-out=unknown.tfplan")
	tr.config("known type change with unknown opt-in", lifecycleOtherType(importedFailed(name, "observed",
		"  allow_replace = terraform_data.pending.output\n"))+`
resource "terraform_data" "pending" { input = true }
`)
	tr.expect(1, "plan", "-out=refused.tfplan")
	tr.config("same type, explicitly tainted", importedFailed(name, "observed", ""))
	tr.expect(0, "taint", clusterType+".test")
	// The row belongs to a UID, so its cluster can be replaced without a token.
	tr.expect(0, "plan", "-out=tainted.tfplan")
	mustSay(tr.t, "tainted plan", tr.c.must("show", "tainted.tfplan"), clusterType+".test is tainted, so", "must be replaced", "1 to add, 0 to change, 1 to destroy")
	tr.expect(0, "untaint", clusterType+".test")
	tr.expect(0, "destroy", "-auto-approve")
}

// Rewrite only a successful GET. The POST and the preflight 404s go through
// unchanged, so teardown cannot be mistaken for a wait before submission.
func observeLifecycle(tr *lifecycleTrace, name, state string) {
	tr.setEdit(func(resp *http.Response) error {
		return editClusterRead(resp, clusterAPIPath(name), func(row map[string]any) int {
			row["state"] = state
			return http.StatusOK
		})
	})
}

func traceAcceptedDeleting(tr *lifecycleTrace) {
	name := "lc-" + tr.name
	tr.t.Cleanup(func() { cancelAndRemoveFromFake(tr.t, name) })
	tr.config("slow, keep, create 2s", timeoutConfig(name, "2s", true))
	observeLifecycle(tr, name, "deleting")
	tr.expect(1, "apply", "-auto-approve")
}

func traceUpdatingResume(tr *lifecycleTrace) {
	name := "lc-" + tr.name
	tr.t.Cleanup(func() { cancelAndRemoveFromFake(tr.t, name) })
	tr.config("slow, keep, create 2s", timeoutConfig(name, "2s", true))
	tr.expect(1, "apply", "-auto-approve")
	observeLifecycle(tr, name, "updating")
	tr.expect(0, "plan", "-out=wait.tfplan")
	tr.setEdit(nil)
	awaitFakeState(tr.t, clusterAPIPath(name), "active")
	tr.expect(0, "apply", "wait.tfplan")
	tr.expect(0, "plan", "-detailed-exitcode")
}

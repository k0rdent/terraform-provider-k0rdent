package acceptance

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

func holdLifecyclePoll(path string) func(*http.Request) func(http.ResponseWriter, *http.Request) {
	return func(r *http.Request) func(http.ResponseWriter, *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != path+"/runtime/events" {
			return nil
		}
		return func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	}
}

func traceInterrupt(tr *lifecycleTrace, withToken bool) {
	name := "lc-" + tr.name
	path := clusterAPIPath(name)
	tr.t.Cleanup(func() { cancelAndRemoveFromFake(tr.t, name) })
	config := importedFailed(name, neverSettles, "")
	if withToken {
		config = importedFailed(name, neverSettles, "  create_token = \"trace-interrupt-token\"\n")
	}
	tr.config("create held at the first event read", config)
	tr.setIntercept(holdLifecyclePoll(path))
	tr.runWith(tr.signalAfter("GET "+path+"/runtime/events?limit=500 -> held", os.Interrupt), "apply", "-auto-approve")
	tr.setIntercept(nil)
	tr.expect(0, "plan", "-out=next.tfplan")
	tr.expect(0, "destroy", "-auto-approve")
}

func traceTokenTimeout(tr *lifecycleTrace) {
	const name = "lc-token-timeout"
	tr.t.Cleanup(func() { cancelAndRemoveFromFake(tr.t, name) })
	tr.config("durable token, default timeout policy", importedFailed(name, neverSettles,
		"  create_token = \"trace-timeout-token\"\n  timeouts { create = \"1s\" }\n"))
	tr.expect(1, "apply", "-auto-approve")
	tr.expect(0, "plan", "-out=next.tfplan")
	tr.expect(0, "destroy", "-auto-approve")
}

func traceLostCreate(tr *lifecycleTrace) {
	const name, token = "lc-kill-token", "lc-kill-token"
	path := clusterAPIPath(name)
	tr.t.Cleanup(func() { cancelAndRemoveFromFake(tr.t, name) })
	config := func(value, extra string) string {
		return importedFailed(name, createsSlowly, fmt.Sprintf("  create_token = %q\n", value)+keepCreate+extra)
	}
	tr.config("durable token, first event read held", config(token, ""))
	tr.setIntercept(holdLifecyclePoll(path))
	tr.runWith(tr.signalAfter("GET "+path+"/runtime/events?limit=500 -> held", os.Kill), "apply", "-auto-approve")
	tr.setIntercept(nil)
	requireNoManagedState(tr.t, tr.c)
	awaitFakeState(tr.t, path, "active")
	uid := fakeUID(tr.t, path)

	tr.config("wrong token, original scope", config("wrong-trace-token", ""))
	tr.expect(1, "apply", "-auto-approve")
	// That project has no such cluster, so `adopt_only` records an empty row.
	tr.config("correct token, wrong project", config(token, "  project = \"example\"\n  adopt_only = true\n"))
	tr.expect(0, "apply", "-auto-approve")
	if rows := tr.c.rowsAt(clusterType + ".test"); len(rows) != 1 || rows[0] != (heldRow{}) {
		tr.t.Errorf("adopt_only in a project without the cluster left %+v, want one empty row", rows)
	}

	tr.config("correct token and scope", config(token, ""))
	tr.expect(0, "plan", "-out=claim.tfplan")
	tr.expect(0, "apply", "claim.tfplan")
	if got := assertCreateOutcome(tr.t, tr.c, name, "active", false); got != uid {
		tr.t.Errorf("the claim ended with cluster %s, want the lost one, %s", got, uid)
	}
	tr.expect(0, "destroy", "-auto-approve")
}

func traceAdoptConfig(tr *lifecycleTrace, name, token string) string {
	tr.c.addEnv("TF_VAR_adopt_only", "true")
	tr.c.addEnv("TF_VAR_cluster_id", name)
	tr.c.addEnv("TF_VAR_create_token", token)
	_, variables, _ := strings.Cut(adoptOnlyConfig(), "\nvariable ")
	return "\nvariable " + variables
}

func traceAdoptAbsent(tr *lifecycleTrace) {
	const name = "lc-adopt-absent"
	tr.config("direct adopt-only create with no cluster", importedFailed(name, "lc",
		"  create_token = \"trace-lookup-token\"\n  adopt_only = true\n"))
	tr.expect(0, "apply", "-auto-approve")
	tr.expect(0, "destroy", "-auto-approve")
	tr.config("the guide's module over an absent name", traceAdoptConfig(tr, name, "trace-lookup-token"))
	tr.expect(0, "plan", "-out=adopt.tfplan")
	tr.expect(0, "apply", "adopt.tfplan")
	tr.expect(0, "plan", "-destroy", "-out=destroy.tfplan")
	tr.expect(0, "apply", "destroy.tfplan")
	requireNoManagedState(tr.t, tr.c)
}

func traceAdoptState(tr *lifecycleTrace, state, marker string) {
	name, token := "lc-"+tr.name, "trace-adopt-token"
	uid := seedCluster(tr.t, clusterCollection, name, marker, token, state)
	if state == "failed" {
		// A read during the window records that it's still open, so a refresh
		// that crosses its end would have a change to report.
		awaitFailureWindow(tr.t, clusterAPIPath(name))
	}
	tr.config("adopt a "+state+" cluster with a different display name", traceAdoptConfig(tr, name, token))
	tr.expect(0, "plan", "-out=adopt.tfplan")
	tr.expect(0, "apply", "adopt.tfplan")
	if got := tr.c.cliInstance(clusterType + ".test").Attributes.UID; got != uid {
		tr.t.Error("adoption did not retain the seeded UID")
	}
}

func traceStaleAdopt(tr *lifecycleTrace) {
	const name, token = "lc-adopt-changed", "trace-adopt-before"
	seedCluster(tr.t, clusterCollection, name, "acceptance", token, "active")
	tr.config("adopt a cluster by its token", traceAdoptConfig(tr, name, token))
	tr.expect(0, "plan", "-out=adopt.tfplan")
	tr.note("the platform's token tag changed after the plan")
	if err := patchFake(clusterAPIPath(name), fmt.Sprintf(`{"tags":{%q:"trace-adopt-after"}}`, createTokenKey)); err != nil {
		tr.t.Fatal(err)
	}
	tr.expect(0, "apply", "adopt.tfplan")
	tr.expect(0, "plan")
}

func traceDelayedFailure(tr *lifecycleTrace) {
	const name = "lc-delayed-failure"
	path := clusterAPIPath(name)
	tr.t.Cleanup(func() { cancelAndRemoveFromFake(tr.t, name) })
	config := createOutcomeConfig(name, createFails, keepCreate+activeClusterPostcondition)
	short := createOutcomeConfig(name, createFails, keepCreate+"  timeouts { create = \"1s\" }\n"+activeClusterPostcondition)
	completed := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	var windowPassed atomic.Bool
	tr.setEdit(func(resp *http.Response) error {
		return editClusterRead(resp, path, func(row map[string]any) int {
			if op, ok := row["operation"].(map[string]any); ok && row["state"] == "failed" {
				op["completedAt"] = completed.Format(time.RFC3339)
				date := completed
				if windowPassed.Load() {
					date = date.Add(2 * time.Second)
				}
				resp.Header.Set("Date", date.Format(http.TimeFormat))
			}
			return http.StatusOK
		})
	})
	tr.config("first deadline is shorter than the failure window", short)
	tr.expect(1, "apply", "-auto-approve")
	awaitFakeState(tr.t, path, "failed")
	windowPassed.Store(true)
	tr.note("the platform clock advances by the failure window")

	tr.config("longer budget for the confirmation", config)
	tr.expect(0, "plan", "-out=wait.tfplan")
	tr.expect(1, "apply", "wait.tfplan")
	tr.expect(0, "plan", "-out=replace.tfplan")
	keep := strings.Replace(config, keepCreate, keepCreate+"  on_failed         = \"keep\"\n", 1)
	tr.config("keep vetoes replacement with the same proof", keep)
	tr.expect(0, "plan", "-out=keep.tfplan")
	tr.expect(0, "destroy", "-auto-approve")
}

// cancelFailedRead makes a failed read the CANCELLED platform's answer.
func cancelFailedRead(row map[string]any) {
	changeFailedCluster(row, "cancelled")
	row["stateReason"] = "CANCELLED"
}

// cancelledFailureEdit answers each failed read of the cluster at path as the
// CANCELLED platform does.
func cancelledFailureEdit(path string) func(*http.Response) error {
	return func(resp *http.Response) error {
		return editClusterRead(resp, path, func(row map[string]any) int {
			if row["state"] == "failed" {
				cancelFailedRead(row)
			}
			return http.StatusOK
		})
	}
}

func traceUnprovedFailure(tr *lifecycleTrace, change string) {
	name := "lc-" + tr.name
	path := clusterAPIPath(name)
	tr.t.Cleanup(func() { cancelAndRemoveFromFake(tr.t, name) })
	var showedActive atomic.Bool
	tr.setEdit(func(resp *http.Response) error {
		return editClusterRead(resp, path, func(row map[string]any) int {
			if row["state"] != "failed" {
				return http.StatusOK
			}
			switch change {
			case "active":
				if showedActive.CompareAndSwap(false, true) {
					changeFailedCluster(row, "active")
				}
			case "cancelled":
				cancelFailedRead(row)
			default:
				if op, ok := row["operation"].(map[string]any); ok {
					delete(op, change)
				}
			}
			return http.StatusOK
		})
	})
	tr.config("keep with altered failure evidence", importedFailed(name, createFails, keepCreate))
	tr.note("alter failed reads: %s", change)
	tr.expect(0, "apply", "-auto-approve")
	if change == "active" && !showedActive.Load() {
		tr.t.Fatal("the create never received the active response")
	}
	tr.expect(0, "plan", "-out=next.tfplan")
	tr.setEdit(nil)
	// The unedited reads prove the failed create once the window is over, and the
	// destroy then plans a replacement first, with three more reads.
	awaitFailureWindow(tr.t, path)
	tr.expect(0, "destroy", "-auto-approve")
}

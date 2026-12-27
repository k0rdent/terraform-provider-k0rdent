package acceptance

import (
	"os"
	"runtime"
	"testing"
)

// lifecycleScenario is one scripted sequence whose trace is a golden file.
// row names the row of the redesign's proof table it covers.
type lifecycleScenario struct {
	name, row string
	run       func(tr *lifecycleTrace)
}

// The rows of the proof table.
const (
	rowKeep    = "keep timeout, interrupt with token, hard kill"
	rowAdopt   = "adopt absent, failed, creating, changed after plan"
	rowDelayed = "delayed or ambiguous failure"
	rowStale   = "stale proof and saved destroy"
	rowMixed   = "mixed resume or partial change"
	rowDestroy = "busy destroy, stopped destroy, VPC gone"
	rowGuard   = "guard and message parity"
	rowOlder   = "older state and token retention"
	rowShared  = "shared initial and resumed create"
)

// lifecycleScenarios is every trace. Each scenario names its own objects
// (lc-<name>), so they run in parallel against the one stand-in.
var lifecycleScenarios = []lifecycleScenario{
	{"post-acceptance-deleting", rowKeep, traceAcceptedDeleting},
	{"resume-updating", rowKeep, traceUpdatingResume},
	{"keep-timeout", rowKeep, func(tr *lifecycleTrace) {
		tr.config("slow, keep, create 2s", timeoutConfig("lc-keep-timeout", "2s", true))
		tr.run("apply", "-auto-approve")
		tr.run("plan", "-out=wait.tfplan")
		tr.run("destroy", "-auto-approve")
	}},
	{"taint-timeout", rowKeep, func(tr *lifecycleTrace) {
		tr.config("slow, default taint, create 2s", timeoutConfig("lc-taint-timeout", "2s", false))
		tr.run("apply", "-auto-approve")
		tr.run("plan", "-out=replace.tfplan")
		tr.run("destroy", "-auto-approve")
	}},
	{"interrupt-with-token", rowKeep, func(tr *lifecycleTrace) { traceInterrupt(tr, true) }},
	{"interrupt-without-token", rowKeep, func(tr *lifecycleTrace) { traceInterrupt(tr, false) }},
	{"timeout-with-token-alone", rowKeep, traceTokenTimeout},
	{"kill-then-token-adopts", rowKeep, traceLostCreate},
	{"adopt-absent", rowAdopt, traceAdoptAbsent},
	{"adopt-failed", rowAdopt, func(tr *lifecycleTrace) { traceAdoptState(tr, "failed", createFails) }},
	{"adopt-creating", rowAdopt, func(tr *lifecycleTrace) { traceAdoptState(tr, "creating", neverSettles) }},
	{"adopt-changed-after-plan", rowAdopt, traceStaleAdopt},
	{"create-fails-keep", rowDelayed, func(tr *lifecycleTrace) {
		tr.config("fails, keep", importedFailed("lc-fails-keep", createFails, keepCreate))
		tr.run("apply", "-auto-approve")
		tr.run("plan", "-out=next.tfplan")
		tr.run("destroy", "-auto-approve")
	}},
	{"delayed-create-failure", rowDelayed, traceDelayedFailure},
	{"failure-without-execution", rowDelayed, func(tr *lifecycleTrace) { traceUnprovedFailure(tr, "executionId") }},
	{"failure-without-completion", rowDelayed, func(tr *lifecycleTrace) { traceUnprovedFailure(tr, "completedAt") }},
	{"cancelled-create-failure", rowDelayed, func(tr *lifecycleTrace) { traceUnprovedFailure(tr, "cancelled") }},
	{"failure-after-active-read", rowDelayed, func(tr *lifecycleTrace) { traceUnprovedFailure(tr, "active") }},
	{"stale-completion", rowStale, func(tr *lifecycleTrace) { traceStaleDelete(tr, "later-completion", false) }},
	{"stale-execution", rowStale, func(tr *lifecycleTrace) { traceStaleDelete(tr, "later-operation", false) }},
	{"stale-uid", rowStale, func(tr *lifecycleTrace) { traceStaleDelete(tr, "different-uid", false) }},
	{"stale-delete-resend", rowStale, func(tr *lifecycleTrace) { traceStaleDelete(tr, "later-completion", true) }},
	{"saved-destroy-after-recovery", rowStale, traceSavedDestroy},
	{"mixed-resume-confirm-fails", rowMixed, traceMixedResume},
	{"metadata-confirm-fails", rowMixed, tracePartialChange},
	{"busy-destroy-waits", rowDestroy, func(tr *lifecycleTrace) {
		extra := "  on_create_timeout = \"keep\"\n  on_destroy_busy = \"wait\"\n  timeouts {\n    create = \"1s\"\n  }\n"
		tr.config("slow, keep, wait on destroy", importedFailed("lc-busy-wait", createsSlowly, extra))
		tr.run("apply", "-auto-approve")
		tr.run("destroy", "-auto-approve")
	}},
	{"busy-destroy-cancels", rowDestroy, traceBusyCancel},
	{"stopped-destroy", rowDestroy, traceStoppedDestroy},
	{"destroy-after-vpc-release", rowDestroy, traceReleasedVPC},
	{"missing-vpc", rowDestroy, traceMissingVPC},
	{"guard-refuses-type-change", rowGuard, func(tr *lifecycleTrace) {
		traceGuardTypeChange(tr)
	}},
	{"guard-failed-and-immutable", rowGuard, traceGuardFailed},
	{"guard-import-unknown-and-taint", rowGuard, traceGuardImport},
	{"legacy-state-token-retention", rowOlder, traceLegacyToken},
	{"instance-group-create-and-resume", rowShared, traceInstanceGroup},
	{"file-store-create-and-resume", rowShared, traceFileStore},
	{"network-create-and-resume", rowShared, traceNetwork},
}

// TestAccLifecycle_Trace replays every scenario and compares its trace with
// testdata/lifecycle/<name>.golden.
func TestAccLifecycle_Trace(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequences run on unix")
	}
	if os.Getenv("TF_ACC") == "" {
		skipTest(t, "TF_ACC is not set")
	}
	fakeOnly(t, "the replay edits responses and drives the stand-in")
	for _, sc := range lifecycleScenarios {
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()
			tr := newLifecycleTrace(t, sc.name)
			tr.note("row: %s", sc.row)
			sc.run(tr)
			tr.compare()
		})
	}
}

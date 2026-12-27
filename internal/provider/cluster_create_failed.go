package provider

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// The reason comes from the read that found the failure, since the cluster may
// already be gone by the time the wait is reported.
type failedClusterWait struct {
	error
	reason string
}

func (e failedClusterWait) Unwrap() error { return e.error }

const clusterCreateWaitSummary = "The cluster did not become active"

// The replacement guard exempts only this computed path.
var failedCreateReplacementPath = path.Root("state")

type createStage uint8

const (
	createClaim createStage = iota
	createWait
	createReadback
	createResumeWait
	createPlan
)

type createFacts struct {
	stage                                  createStage
	id, uid, state                         string
	readbackState, remoteDetail, sent      string
	keep, token, adopt, created, sawActive bool
	found                                  bool
	err                                    error
	diagnostics                            diag.Diagnostics
	failure                                failedRead
	record                                 createRecord
	latest                                 clusterNow
	onFailed, onCreateTimeout              types.String
	window                                 time.Duration
}

type createVerdict struct {
	clear, project, resume, replace bool
	state                           string
	failedAt                        time.Time
	diagnostics                     diag.Diagnostics
}

func decideCreate(f createFacts) (v createVerdict) {
	switch f.stage {
	case createPlan:
		return planCreateVerdict(f)
	case createClaim:
		if !f.adopt && !f.created && f.token && !f.keep && f.state == failedState {
			v.diagnostics.AddError("The cluster matching the create token is already failed",
				"Nothing was recorded or deleted. Set `on_create_timeout = \"keep\"` to retain it on a normal apply. Also set `adopt_only = true` to record it before destroying it.")
		}
		return v
	case createReadback:
		return readbackVerdict(f)
	case createResumeWait:
		return resumedFailureVerdict(f)
	}
	var failed failedClusterWait
	var identity *clusterIdentityError
	stopped := stillRunning(f.err) && !failedWhenStopped(f.err)
	switch {
	case errors.As(f.err, &failed):
		return failedCreateVerdict(f, failed)
	case f.uid == "" && errors.As(f.err, &identity):
		v.clear = true
		addAdvisedError(&v.diagnostics, "Could not confirm the cluster's identity",
			"State records no cluster. The next plan with the same configuration finds this create's cluster by its create token.", f.err)
	case stopped && (f.keep || waitInterrupted(f.err) && f.token):
		last, warning := stoppedCreateWarning(f.err)
		return createVerdict{state: last, diagnostics: diag.Diagnostics{warning}}
	case f.keep && f.uid != "":
		addWaitError(&f.diagnostics, clusterCreateWaitSummary, f.err)
		return uncertainCreate(f)
	case stopped && f.token:
		v.diagnostics.AddError("The cluster is still being created", createErrorText(f.err)+
			"\n\nNothing was cancelled or deleted. Terraform taints the cluster, so the next apply replaces it. `on_destroy_busy` controls whether that destroy cancels the operation or waits for it. "+
			"Set `on_create_timeout = \"keep\"` to keep a timed-out create untainted and wait for the same cluster on the next apply. Raise `timeouts.create` if this happens often.")
	case stopped:
		addCreateStillRunning(&v.diagnostics, "cluster", ResourceName(clusterResourceSuffix), f.err, true)
	default:
		addWaitError(&v.diagnostics, clusterCreateWaitSummary, f.err)
	}
	return v
}

func readbackVerdict(f createFacts) createVerdict {
	if f.diagnostics.HasError() {
		return uncertainCreate(f)
	}
	f.diagnostics = slices.Clone(f.diagnostics)
	switch {
	case !f.found:
		f.diagnostics.AddError("The new cluster could not be read back", fmt.Sprintf("`createCluster` reported %q as created but reading it answered 404.", f.id))
	case f.adopt || f.readbackState == string(k0rdent.ClusterStateActive):
		return createVerdict{project: true, diagnostics: f.diagnostics}
	case f.readbackState == failedState:
		failed := failedClusterWait{error: fmt.Errorf("the cluster reads `failed`%s", f.failure.Detail), reason: f.failure.Reason}
		f.err = failed
		return failedCreateVerdict(f, failed)
	default:
		f.diagnostics.AddError(clusterCreateWaitSummary, fmt.Sprintf("The cluster readback reports %q.", f.readbackState))
	}
	return uncertainCreate(f)
}

func uncertainCreate(f createFacts) createVerdict {
	if !f.keep || f.uid == "" {
		return createVerdict{diagnostics: f.diagnostics}
	}
	v := createVerdict{state: f.state}
	last := "The platform hasn't reported a lifecycle state."
	if f.state != "" {
		last = fmt.Sprintf("The last observed lifecycle state was `%s`.", f.state)
	}
	if f.state == string(k0rdent.ClusterStateActive) {
		v.state = "" // Stale readiness must not satisfy an active postcondition.
	}
	for _, d := range f.diagnostics.Errors() {
		v.diagnostics.AddWarning("Could not confirm the cluster after create", redactDiagnosticText(d.Summary()+": "+d.Detail())+
			"\n\n"+last+" State records the cluster UID untainted. Nothing was deleted. Plan again to refresh it. To fail the run instead, require `self.state == \"active\"` in a postcondition.")
	}
	v.diagnostics.Append(f.diagnostics.Warnings()...)
	return v
}

func createErrorText(err error) string {
	return redactDiagnosticText(err.Error() + requestIDLine(requestIDIn(err)))
}

func (f createFacts) ownFailure() bool {
	mark := f.record
	if !mark.pending() || f.sawActive {
		return false
	}
	mark.CompletedAt = f.latest.completed
	return mark.matches(f.latest)
}

const failedCreateSummary = "The platform failed the cluster create"
const createFailurePostcondition = " Use a `self.state == \"active\"` postcondition to fail the run when the cluster isn't ready."

func failedCreateVerdict(f createFacts, failed failedClusterWait) (v createVerdict) {
	v.state = failedState
	if !f.keep || f.uid == "" {
		addAdvisedError(&v.diagnostics, clusterCreateWaitSummary, "Nothing was deleted. Terraform marks the cluster tainted. The next apply plans to replace it. To only remove it, run `terraform destroy`.", f.err)
		return v
	}
	next := "The next normal apply can wait for it again if it still reads `failed`."
	switch {
	case failed.reason == string(k0rdent.StateReasonCANCELLED):
		next = "The next plan keeps it as cancelled."
	case f.created && f.ownFailure() && !failedWhenStopped(f.err):
		v.failedAt = f.latest.completed
		next = "The next plan replaces it if the same create operation still reads `failed`, unless `on_failed` is `keep` or the plan is adopt-only."
	}
	summary := failedCreateSummary
	if !f.created {
		summary = "The adopted cluster is failed"
	}
	v.diagnostics.AddWarning(summary, createErrorText(f.err)+"\n\nState records the cluster untainted. Nothing was deleted. "+next+createFailurePostcondition)
	return v
}

func resumedFailureVerdict(f createFacts) (v createVerdict) {
	var failed failedClusterWait
	if !errors.As(f.err, &failed) {
		if refusedByPlatform(f.err) {
			addAdvisedError(&v.diagnostics, "The cluster was deleted while its create was waited for",
				f.sent+" Plan again with the same configuration: once the platform answers 404 for the cluster, the plan creates it again.", f.err)
		}
		return v
	}
	if !f.ownFailure() {
		return v
	}
	detail := redactDiagnosticText(failed.Error())
	if failedWhenStopped(f.err) {
		stopped := "this run's create timeout ended first"
		if waitInterrupted(f.err) {
			stopped = "this run was interrupted first"
		}
		v.diagnostics.AddError(failedCreateSummary, detail+"\n\n"+
			fmt.Sprintf("The provider hasn't recorded a failed create: %s. The cluster must stay `failed` for %s after the operation completed. Nothing was deleted. "+
				"Plan again with the same configuration. After that window, apply records the failure without waiting, and the plan after it replaces the cluster.", stopped, shortDuration(f.window)))
		return v
	}
	v.failedAt = f.latest.completed
	v.diagnostics.AddWarning(failedCreateSummary, detail+"\n\nState records the cluster untainted with its UID and failed create operation. "+
		"Nothing was deleted. The next same-configuration plan replaces it."+createFailurePostcondition)
	return v
}

var clusterTenantState = tenantState{noun: "cluster",
	loses: "A cluster runs tenant workloads, and a replacement deletes it, its nodes and " +
		"everything scheduled on them before a new, empty cluster is created.",
	letsThrough: func(ctx context.Context, p path.Path, private privateState) bool {
		return p.Equal(failedCreateReplacementPath) && loadCreateRecord(ctx, private, heldUID(ctx, private)).failed()
	}}

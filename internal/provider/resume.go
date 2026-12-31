package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var unsettledCreateKey = privateKey[bool]{"create_unsettled", "the unfinished create"}

func createUnsettled(ctx context.Context, private privateState) bool {
	marked, _ := unsettledCreateKey.get(ctx, private)
	return marked
}

func recordStoppedCreate(ctx context.Context, err error, state *tfsdk.State, private privateWriter, diags *diag.Diagnostics) {
	if goingAway(stoppedCreateState(err)) {
		return // Every apply refuses the marked row until the object is gone.
	}
	if failedWhenStopped(err) || refusedByPlatform(err) {
		diags.Append(unsettledCreateKey.clear(ctx, private)...)
		return
	}
	diags.Append(unsettledCreateKey.set(ctx, private, true)...)
	var stopped stoppedWaiting
	if errors.As(err, &stopped) && stopped.last != "" {
		diags.Append(state.SetAttribute(ctx, path.Root(nameState), types.StringValue(stopped.last))...)
	}
}

func stoppedCreateState(err error) string {
	var teardown teardownRefusal
	if errors.As(err, &teardown) {
		return teardown.state
	}
	var stopped stoppedWaiting
	if errors.As(err, &stopped) {
		return stopped.last
	}
	return ""
}

// A resume can't change these, so they're never planned unknown: a dependent that replaces on one would replace itself.
var keptThroughResume = map[string]bool{"id": true, "uid": true, nameRegion: true, nameProject: true, nameSSHAccess: true, "allocate_gateway": true}

func priorState(ctx context.Context, state tfsdk.State) string {
	var prior types.String
	if state.GetAttribute(ctx, path.Root(nameState), &prior).HasError() {
		return ""
	}
	return prior.ValueString()
}

func (p resumable[M]) reportStopped(ctx context.Context, err error, failed bool, diags *diag.Diagnostics) {
	advice := func() string {
		if p.replace != nil {
			return p.replace(ctx)
		}
		return fmt.Sprintf("To create it again, run "+shellCommands("terraform apply -replace='<address>'")+", with this "+
			"resource's address, such as %s.example. If the ID is derived, use a fresh `create_token` for replacement.", p.resourceName)
	}
	switch {
	case stillRunning(err) && !failedWhenStopped(err):
		addCreateStillRunning(diags, p.kind, p.resourceName, err, false)
	case failed:
		addAdvisedError(diags, fmt.Sprintf("The %s is still failed", p.kind),
			fmt.Sprintf("The platform reported this %s `failed`, and it didn't return to `active` while "+
				"the apply waited. Nothing was deleted. %s", p.kind, advice()), err)
	case !refusedByPlatform(err) && !failedWhenStopped(err):
		addAdvisedError(diags, fmt.Sprintf("Could not finish waiting for the %s's create", p.kind),
			fmt.Sprintf("%s The %s stays in state as it was. Plan again with the same configuration to "+
				"wait for it again.", writtenSoFar(ctx), p.kind), err)
	default:
		addAdvisedError(diags, fmt.Sprintf("The %s's create failed", p.kind),
			fmt.Sprintf("An earlier apply stopped waiting for this %s's create, and the platform has since "+
				"reported it failed. Nothing was deleted. %s", p.kind, advice()), err)
	}
}

func untaintAdvice(kind, resourceName string) string {
	return fmt.Sprintf("To keep this same %s and wait if its create is unfinished, run these commands, %s:\n\n"+
		shellCommands("    terraform untaint '<address>'\n"+
			"    terraform apply")+"\n\n"+
		"Don't run `terraform apply` first. Terraform plans to replace a tainted resource. "+
		"%s", kind, addressHint(resourceName), replacementRisk(kind))
}

type createWaitReadback[M any] struct {
	read                    func() (M, bool, diag.Diagnostics)
	goneSummary, goneDetail string
}

// createStop is what a create's stopped wait needs to decide its row: the
// UID the create verified, and whether `on_create_timeout` is `keep`.
type createStop struct {
	kind, resourceName, uid string
	keep                    bool
}

func (s createStop) kept(err error) bool { return keepsStoppedCreate(err, s.uid, s.keep) }

func finishCreateWait[M any](err error, stop createStop, failed func(error),
	readback createWaitReadback[M], diags *diag.Diagnostics) (M, bool) {
	if err != nil {
		switch {
		case stop.kept(err):
			_, warning := keptCreateWarning(stop.kind, stop.resourceName, "If the next refresh reads it `active`, the plan is empty. ", err)
			diags.Append(warning)
		case stillRunning(err) && !failedWhenStopped(err):
			addCreateStillRunning(diags, stop.kind, stop.resourceName, err, true)
		default:
			failed(err)
		}
		var none M
		return none, false
	}
	return readSettled(readback.read, readback.goneSummary, readback.goneDetail, diags)
}

func readSettled[M any](read func() (M, bool, diag.Diagnostics), goneSummary, goneDetail string, diags *diag.Diagnostics) (M, bool) {
	var none M
	got, found, readDiags := read()
	diags.Append(readDiags...)
	if diags.HasError() {
		return none, false
	}
	if !found {
		diags.AddError(goneSummary, goneDetail)
		return none, false
	}
	return got, true
}

func addCreateStillRunning(diags *diag.Diagnostics, kind, resourceName string, err error, tainted bool) {
	summary := fmt.Sprintf("The %s is still being created", kind)
	detail := redactDiagnosticText(err.Error()+errorRequestIDs(err)) + "\n\n"
	if tainted {
		detail += fmt.Sprintf("Nothing was cancelled or deleted. The %s is in state, and Terraform marks it "+
			"tainted because its create returned this error.\n\n", kind) + untaintAdvice(kind, resourceName)
	} else {
		detail += fmt.Sprintf("Nothing was cancelled or deleted, and the %s stays in state. Next, run "+
			"`terraform apply` again to keep waiting for it.", kind)
	}
	if !waitInterrupted(err) {
		detail += " If a create routinely takes this long, raise `create` in the resource's `timeouts` " +
			"block before applying."
	}
	diags.AddError(summary, detail)
}

func writtenSoFar(ctx context.Context) string {
	sent, ok := ctx.Value(sentKey{}).(*[]string)
	switch {
	case !ok || len(*sent) == 0:
		return "Nothing was written."
	case len(*sent) == 1:
		return "The " + (*sent)[0] + " was sent. Nothing more was written."
	}
	last := len(*sent) - 1
	return "The " + strings.Join((*sent)[:last], ", the ") + " and the " + (*sent)[last] + " were sent. Nothing more was written."
}

type sentKey struct{}

type resumable[M any] struct {
	kind            string
	resourceName    string
	timeout         func(context.Context, time.Duration) (time.Duration, diag.Diagnostics)
	fallback        time.Duration
	wait            func(ctx context.Context) error
	reportWait      func(error) bool
	read            func(ctx context.Context) (M, bool, diag.Diagnostics)
	errorState      func(ctx context.Context, state *tfsdk.State, last string) diag.Diagnostics
	waitsOutFailed  func(ctx context.Context, was string, private privateState) bool
	identityError   func(ctx context.Context, err error, diags *diag.Diagnostics) bool
	classify        func(ctx context.Context, got M) (state string, pending bool, err error)
	afterRead       func(ctx context.Context, got *M) diag.Diagnostics
	resumeUnknown   bool
	observationOnly bool
	replace         func(context.Context) string
}

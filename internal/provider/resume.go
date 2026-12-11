package provider

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const creatingState = "creating"

// A resume can't change these, so they're never planned unknown: a dependent that replaces on one would replace itself.
var keptThroughResume = map[string]bool{"id": true, nameRegion: true, nameProject: true, nameSSHAccess: true}

func priorState(ctx context.Context, state tfsdk.State) string {
	var prior types.String
	if state.GetAttribute(ctx, path.Root(nameState), &prior).HasError() {
		return ""
	}
	return prior.ValueString()
}

func planResume(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	planWaitOn(ctx, req, resp, creatingState)
}

func planWaitOn(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, waitOn string, keep ...string) {
	if req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() || priorState(ctx, req.State) != waitOn {
		return
	}
	var plan, config map[string]tftypes.Value
	if resp.Plan.Raw.As(&plan) != nil || req.Config.Raw.As(&config) != nil {
		return
	}
	// A copy: the map As fills shares the value's own.
	planned := make(map[string]tftypes.Value, len(plan))
	for name, v := range plan {
		planned[name] = v
	}
	for name, a := range resp.Plan.Schema.GetAttributes() {
		v, ok := planned[name]
		if !ok || !a.IsComputed() || keptThroughResume[name] || slices.Contains(keep, name) || !v.IsKnown() {
			continue
		}
		if c, set := config[name]; set && !c.IsNull() {
			continue
		}
		if name == nameState || v.IsNull() {
			planned[name] = tftypes.NewValue(v.Type(), tftypes.UnknownValue)
		}
	}
	resp.Plan.Raw = tftypes.NewValue(resp.Plan.Raw.Type(), planned)
}

const (
	onFailedAttribute        = "on_failed"
	onCreateTimeoutAttribute = "on_create_timeout"
)

// Not `on_destroy_busy`: an apply that changes it alone mustn't wait.
var providerOnly = map[string]bool{nameTimeouts: true, allowReplaceAttribute: true, onFailedAttribute: true,
	onCreateTimeoutAttribute: true}

func onlyResume(plan, state tftypes.Value) bool {
	var planned, prior map[string]tftypes.Value
	if plan.As(&planned) != nil || state.As(&prior) != nil {
		return false
	}
	for name, v := range planned {
		if !v.IsKnown() || providerOnly[name] {
			continue
		}
		if !v.IsFullyKnown() || !v.Equal(prior[name]) {
			return false
		}
	}
	return true
}

func fillUnknown(plan, fresh tftypes.Value) (tftypes.Value, error) {
	var planned, read map[string]tftypes.Value
	if err := plan.As(&planned); err != nil {
		return tftypes.Value{}, err
	}
	if err := fresh.As(&read); err != nil {
		return tftypes.Value{}, err
	}
	out := make(map[string]tftypes.Value, len(planned))
	for name, v := range planned {
		out[name] = v
		if !v.IsKnown() {
			out[name] = read[name]
		}
	}
	return tftypes.NewValue(plan.Type(), out), nil
}

type resumable[M any] struct {
	kind           string
	resourceName   string
	timeout        func(context.Context, time.Duration) (time.Duration, diag.Diagnostics)
	fallback       time.Duration
	wait           func(ctx context.Context) error
	reportWait     func(error) bool
	read           func(ctx context.Context) (M, bool, diag.Diagnostics)
	errorState     func(ctx context.Context, state *tfsdk.State) diag.Diagnostics
	waitsOutFailed func(ctx context.Context, was string, private privateState) bool
	identityError  func(ctx context.Context, err error, diags *diag.Diagnostics) bool
	resumeUnknown  bool
	replace        string
}

func (p resumable[M]) resume(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) bool {
	return onlyResume(req.Plan.Raw, req.State.Raw) && p.finish(ctx, req, resp)
}

func (p resumable[M]) finish(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) bool {
	was := priorState(ctx, req.State)
	failed := p.waitsOutFailed != nil && p.waitsOutFailed(ctx, was, req.Private)
	if was != creatingState && !failed && (!p.resumeUnknown || was != "") {
		return false
	}
	ctx, cancel := withTimeout(ctx, p.timeout, p.fallback, &resp.Diagnostics)
	defer cancel()
	defer func() {
		if resp.Diagnostics.HasError() && p.errorState != nil {
			resp.Diagnostics.Append(p.errorState(ctx, &resp.State)...)
		}
	}()
	if resp.Diagnostics.HasError() {
		return true
	}
	err := p.wait(ctx)
	switch {
	case p.identityError != nil && p.identityError(ctx, err, &resp.Diagnostics):
		return true
	case err != nil && p.reportWait != nil && p.reportWait(err):
		return true
	case err != nil:
		p.reportStopped(ctx, err, failed, &resp.Diagnostics)
		return true
	}
	got, ok := readSettled(func() (M, bool, diag.Diagnostics) { return p.read(ctx) },
		fmt.Sprintf("The %s disappeared while its create finished", p.kind),
		fmt.Sprintf("The %s settled, and reading it back answered 404.", p.kind), &resp.Diagnostics)
	if !ok {
		return true
	}
	fresh := tfsdk.State{Schema: req.Plan.Schema, Raw: tftypes.NewValue(req.Plan.Raw.Type(), nil)}
	resp.Diagnostics.Append(fresh.Set(ctx, &got)...)
	if resp.Diagnostics.HasError() {
		return true
	}
	out, err := fillUnknown(req.Plan.Raw, fresh.Raw)
	if err != nil {
		resp.Diagnostics.AddError("Could not record the finished create", err.Error())
		return true
	}
	var finished M
	resp.Diagnostics.Append(tfsdk.State{Schema: req.Plan.Schema, Raw: out}.Get(ctx, &finished)...)
	if resp.Diagnostics.HasError() {
		return true
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &finished)...)
	return true
}

func (p resumable[M]) reportStopped(ctx context.Context, err error, failed bool, diags *diag.Diagnostics) {
	advice := p.replace
	if advice == "" {
		advice = fmt.Sprintf("To create it again, run `terraform apply -replace=<address>`, with this "+
			"resource's address, such as %s.example.", p.resourceName)
	}
	switch {
	case stillRunning(err) && !failedWhenStopped(err):
		addCreateStillRunning(diags, p.kind, p.resourceName, err, false)
	case !refusedByPlatform(err) && !failedWhenStopped(err):
		addAdvisedError(diags, fmt.Sprintf("Could not finish waiting for the %s's create", p.kind),
			fmt.Sprintf("%s The %s stays in state as it was. Plan again with the same configuration to "+
				"wait for it again.", writtenSoFar(ctx), p.kind), err)
	case failed:
		addAdvisedError(diags, fmt.Sprintf("The %s is still failed", p.kind),
			fmt.Sprintf("The platform reported this %s `failed`, and it didn't return to `active` while "+
				"the apply waited. Nothing was deleted. %s", p.kind, advice), err)
	default:
		addAdvisedError(diags, fmt.Sprintf("The %s's create failed", p.kind),
			fmt.Sprintf("An earlier apply stopped waiting for this %s's create, and the platform has since "+
				"reported it failed. Nothing was deleted. %s", p.kind, advice), err)
	}
}

func untaintAdvice(kind, resourceName string) string {
	return fmt.Sprintf("Next, to wait for this same %s, %s:\n\n"+
		"    terraform untaint <address>\n"+
		"    terraform apply\n\n"+
		"Don't run `terraform apply` first: Terraform would plan to destroy the %s, cancelling what the "+
		"platform has built so far, and create it again.", kind, addressHint(resourceName), kind)
}

type createWaitReadback[M any] struct {
	read                    func() (M, bool, diag.Diagnostics)
	goneSummary, goneDetail string
}

func finishCreateWait[M any](err error, kind, resourceName string, failed func(error),
	readback createWaitReadback[M], diags *diag.Diagnostics) (M, bool) {
	if err != nil {
		if stillRunning(err) && !failedWhenStopped(err) {
			addCreateStillRunning(diags, kind, resourceName, err, true)
		} else {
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
	detail := redactDiagnosticText(err.Error()+requestIDLine(requestIDIn(err))) + "\n\n"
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

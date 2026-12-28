package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
)

type fileStorePatch struct {
	target      clusterTarget
	id          string
	body        k0rdent.FileStoreUpdateRequest
	grants      grantChange
	restChanged bool
	settled     bool
	takeover    bool
	prior       fileStoreModel
	private     privateWriter
	watch       *filestore.StoreWatch
}

func (p *fileStorePatch) grantsStillAllowed(ctx context.Context, diags *diag.Diagnostics) bool {
	live, d := readObject(ctx, fileStoreKind, sdkHTTPReader(p.watch.Read))
	diags.Append(d...)
	if diags.HasError() {
		return false
	}
	diags.Append(grantsRefusedBy(live, p.grants.configured)...)
	return !diags.HasError()
}

func (r *fileStoreResource) patch(ctx context.Context, p *fileStorePatch, diags *diag.Diagnostics) bool {
	answer, sent := r.sendUpdate(ctx, p, diags)
	if !sent {
		return false
	}
	if p.grants.driftOnly() && answer.err == nil && statusOf(answer.response) == http.StatusUnprocessableEntity {
		return r.patchWithoutResend(ctx, p, answer, diags)
	}
	if len(p.grants.drifted) > 0 {
		p.grants.refusals.forget(p.grants.drifted)
		diags.Append(writeRefused(ctx, p.private, p.grants.refusals)...)
	}
	return updateAccepted(answer, diags)
}

func (r *fileStoreResource) sendPatch(ctx context.Context, p *fileStorePatch) sdkHTTPAnswer {
	receipt, exchange, err := managedExchange(ctx, func(ctx context.Context) (filestore.FileStore, behavior.Response, error) {
		return r.meta.fileStoreScope().Client.UpdateFileStore(ctx, p.target.region, p.target.project, p.id, p.body)
	})
	p.settled = observedSettlement(fileStoreStates, receipt).outcome == settled
	return sdkAnswer(exchange, err)
}

func (r *fileStoreResource) sendUpdate(ctx context.Context, patch *fileStorePatch, diags *diag.Diagnostics) (sdkHTTPAnswer, bool) {
	var last *filestore.FileStore
	read := sdkHTTPReader(patch.watch.Read)
	self := dependsOn(fmt.Sprintf("the file store %q", patch.id),
		func(ctx context.Context) (*filestore.FileStore, *http.Response, []byte, error) {
			fs, resp, raw, err := read(ctx)
			if err == nil && fs != nil {
				last = fs
			}
			return fs, resp, raw, err
		},
		fileStoreStates.state, string(k0rdent.FileStoreStateCreating))
	busy := newBusyRetry(operationUpdateFileStore, r.meta.Wait, self)

	var answer sdkHTTPAnswer
	body := &patch.body
	resend, refused := false, false
	waitErr := busy.sendUntilSettled(ctx, func(ctx context.Context) (*http.Response, []byte, error) {
		if resend {
			if refused = patch.refusedBy(last, diags); refused {
				return nil, nil, errResendRefused
			}
			body.Etag = etagAfterWait(ctx, last, patch.prior, body.Etag)
		}
		resend, last = true, nil
		answer = r.sendPatch(ctx, patch)
		return answer.result()
	})
	if waitErr != nil {
		busy.report(diags, "update the file store", answer.response, answer.body, waitErr)
		return sdkHTTPAnswer{}, false
	}
	if err := patch.watch.IdentityError(); err != nil {
		addTypedAPIError(diags, "read the file store", err)
		return sdkHTTPAnswer{}, false
	}
	return answer, !refused
}

var errResendRefused = errors.New("the file store no longer takes this update")

// refusedBy judges the store as read while waiting to send the update again.
func (p *fileStorePatch) refusedBy(live *filestore.FileStore, diags *diag.Diagnostics) bool {
	if live == nil {
		return false
	}
	if refusal := grantsRefusedBy(live, p.grants.configured); p.body.Consumers != nil && refusal.HasError() {
		diags.Append(refusal...)
		return true
	}
	if p.takeover && refuseShrinkingTakeover(live.CapacityGiB, *p.body.CapacityGiB, p.id, diags) {
		return true
	}
	return refuseGrownStore(observedSettlement(fileStoreStates, *live), live.CapacityGiB, *p.body.CapacityGiB, p.id, diags)
}

func etagAfterWait(ctx context.Context, fresh *filestore.FileStore, prior fileStoreModel, sent *string) *string {
	if fresh == nil {
		return sent
	}
	now, diags := fileStoreState(ctx, *fresh, prior)
	if diags.HasError() {
		return sent
	}
	return etagOver(ctx, now, prior, sent)
}

// etagOver takes the newer etag unless a field an update writes has changed.
func etagOver(ctx context.Context, now, prior fileStoreModel, sent *string) *string {
	if sent == nil || now.Etag.ValueString() == "" {
		return sent
	}
	if !now.DisplayName.Equal(prior.DisplayName) || !now.Description.Equal(prior.Description) ||
		!now.CapacityGiB.Equal(prior.CapacityGiB) || !now.Consumers.Equal(prior.Consumers) {
		tflog.Info(ctx, "the file store changed since the plan read it, so the update keeps the "+
			"etag state holds and the platform can refuse it as a concurrent edit", map[string]any{nameStore: now.ID.ValueString()})
		return sent
	}
	return now.Etag.ValueStringPointer()
}

func (r *fileStoreResource) patchWithoutResend(ctx context.Context, p *fileStorePatch, refused sdkHTTPAnswer, diags *diag.Diagnostics) bool {
	if p.restChanged {
		p.body.Consumers = nil
		if !updateAccepted(r.sendPatch(ctx, p), diags) {
			return false
		}
	}
	g := p.grants
	g.refusals.remember(g.report, g.drifted)
	diags.Append(writeRefused(ctx, p.private, g.refusals)...)
	diags.Append(refusedResendWarning(g.drifted, refusalMessage(refused.response, refused.body))...)
	return p.restChanged
}

func updateAccepted(answer sdkHTTPAnswer, diags *diag.Diagnostics) bool {
	httpResp, respBody, err := answer.result()
	if err == nil && statusOf(httpResp) == http.StatusOK {
		return true
	}
	addAPIError(diags, "update the file store", httpResp, respBody, err)
	addConcurrentEditHint(httpResp, respBody, diags)
	return false
}

type grantChange struct {
	report     grantReport
	refusals   refusedResends
	drifted    []string
	changed    bool
	configured []string
}

func planGrantChange(ctx context.Context, plan, state fileStoreModel, private privateState, diags *diag.Diagnostics) (grantChange, bool) {
	g := grantChange{
		report:     grantReportOf(ctx, state.ConsumerStatus, diags),
		refusals:   readRefused(ctx, private),
		changed:    !plan.Consumers.Equal(state.Consumers),
		configured: configuredRefs(plan.Consumers),
	}
	verdicts := judgeGrants(g.report, g.configured, g.refusals)
	if refusal := ungrantableGroupErrors(verdicts.ungrantable); refusal.HasError() {
		diags.Append(refusal...)
		return g, false
	}
	g.drifted = verdicts.resend
	return g, true
}

func (g grantChange) sends() bool { return g.changed || len(g.drifted) > 0 }

func (g grantChange) driftOnly() bool { return !g.changed && len(g.drifted) > 0 }

package provider

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// writeToken sends the configured create token in the update's final write,
// after recording the other changes. If the run stops before this write, the
// previous token digest still applies. The provider may need a read
// to confirm the write.
func (u *clusterUpdate) writeToken(ctx context.Context) {
	u.retag = false
	diags := &u.resp.Diagnostics
	tags, ok := u.tagsToRetag(ctx)
	if !ok {
		return
	}
	tags = keepCreateToken(tags, u.token)
	patchCtx, sends := countSends(context.WithValue(ctx, clusterTokenPatchKey{}, *tags))
	written, answer, body, err := u.send(patchCtx, k0rdent.ClusterUpdateRequest{Tags: tags})
	if written != nil || !neverLanded(*sends, answer, err) {
		u.record.SentDigest = tokenDigest(u.token)
	}
	if written == nil {
		addAPIError(diags, "write the cluster's create token", answer, body, err)
		// If the write may have succeeded, read the cluster once. Record the
		// new token digest only if that read confirms the token. After the
		// platform rejects a write, a matching live token doesn't establish
		// that this deployment set it.
		if !neverLanded(*sends, answer, err) && u.readAfterTokenWrite(ctx).matchesClaim(u.h, u.token) {
			u.recordToken()
		}
		return
	}
	noteSent(ctx, "create token update")
	queued := statusOf(answer) == http.StatusAccepted
	shown := uidOf(written.Uid) == u.h.uid && createTokenOf(&written.Tags) == u.token
	if queued || !shown {
		if !u.confirmToken(ctx, queued) {
			return
		}
	}
	u.recordToken()
}

// recoverBeforeToken waits for cluster recovery as it would for an update
// without a token change. The platform accepts tags on a failed cluster, but
// the provider blocks the write unless `on_failed` permits keeping the
// failure. A failed wait reports the platform's reason and the next step.
func (u *clusterUpdate) recoverBeforeToken(ctx context.Context, resumed resumable[clusterModel]) bool {
	return u.state.State.ValueString() != failedState || !resumed.finish(ctx, *u.req, u.resp) || !u.resp.Diagnostics.HasError()
}

// warnUnreadToken says that a plan can't tell whether the cluster holds the
// configured create token. State from v0.1.0 doesn't record the token until a
// refresh reads it, so a plan without one would leave a new token out silently.
func warnUnreadToken(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	var uid, digest types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("uid"), &uid)...)
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root(tokenDigestAttribute), &digest)...)
	record := loadCreateRecord(ctx, req.Private, heldUID(ctx, req.Private)).withRow(uid, digest)
	if record.UID == "" || record.TagDigest != "" || configuredCreateToken(ctx, req.Config, &resp.Diagnostics).ValueString() == "" {
		return
	}
	resp.Diagnostics.AddAttributeWarning(path.Root(createTokenAttribute), "The plan doesn't check the cluster's create token",
		"`create_token` is set, but state doesn't record which token the cluster holds. That's how provider v0.1.0 left it, and "+
			"only a refresh fills it in. So this plan doesn't write the configured token, unless it replaces the cluster. "+
			"Plan again without `-refresh=false`. If the cluster holds another token, that plan writes the configured one.")
}

// readAfterTokenWrite checks the cluster even after timeout or cancellation so
// state can record a successful write. It rejects a response
// with a different UID.
func (u *clusterUpdate) readAfterTokenWrite(ctx context.Context) clusterAnswer {
	readCtx, cancel := outliveOperation(ctx, time.Minute)
	defer cancel()
	return u.h.get(readCtx)
}

func (u *clusterUpdate) confirmToken(ctx context.Context, queued bool) bool {
	var got clusterAnswer
	cfg := u.r.meta.Wait
	read := afterAcceptedWrite(cfg, func(ctx context.Context) (*cluster.Observation, *http.Response, []byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		got = u.h.get(ctx)
		return got.cluster, got.response, got.raw, got.transport
	})
	waitErr := waitFor(ctx, cfg, "the cluster to finish writing its create token", func(ctx context.Context) (bool, error) {
		_, _, _, err := read(ctx)
		return !u.tokenWritePending(got, queued), err
	})
	if waitErr != nil && ctx.Err() != nil {
		got = u.readAfterTokenWrite(ctx)
	}
	if got.kind == clusterSame && !got.matchesClaim(u.h, u.token) {
		u.resp.Diagnostics.AddError("The cluster doesn't show the new create token yet",
			"The platform took the token write, but a read right after it still showed the earlier token. "+
				"State records every other change. Apply the same configuration again. "+
				"It checks the token, and writes it if it's still missing.")
		return false
	}
	if !confirmClusterClaim(ctx, u.h, got, u.token, &u.resp.Diagnostics) {
		return false
	}
	if waitErr != nil && u.tokenWritePending(got, queued) {
		addWaitError(&u.resp.Diagnostics, "The cluster did not settle after the create token write", waitErr)
	}
	return true
}

func (u *clusterUpdate) tokenWritePending(got clusterAnswer, queued bool) bool {
	if got.kind != clusterSame || got.cluster.Id != u.h.id {
		return false
	}
	// Keep the existing token confirmation result for terminal answers.
	state, err := clusterReadStates.decide(clusterReadStates.settle, *got.cluster)
	if err != nil {
		return false
	}
	switch state {
	case settled:
		return !got.matchesClaim(u.h, u.token)
	case keepWaiting:
		return queued || !got.matchesClaim(u.h, u.token)
	default:
		return false
	}
}

// countSends counts how often the write permit lets a request go out. The
// transport asks it again before each resend.
func countSends(ctx context.Context) (context.Context, *int) {
	sends := new(int)
	permit := ctx.Value(permitKey{})
	return withPermit(ctx, func(ctx context.Context) error {
		err := ownershipGate(context.WithValue(ctx, permitKey{}, permit))
		if err == nil {
			*sends++
		}
		return err
	}), sends
}

// neverLanded reports whether the provider can rule out a successful write.
// Either it never sent the request or the platform rejected the only attempt.
// After a retry, an earlier attempt may have succeeded.
func neverLanded(sends int, answer *http.Response, err error) bool {
	status := statusOf(answer)
	refused := !unanswered(answer, err) && status/100 == 4 && status != http.StatusRequestTimeout
	return sends == 0 || sends == 1 && refused
}

// withoutAnswer returns err unless the platform explicitly rejected the
// request. The client reports rejections as errors even though it
// received a response.
func withoutAnswer(err error) error {
	var answered *k0rdent.APIError
	if errors.As(err, &answered) {
		return nil
	}
	return err
}

// unwrittenTokenReadLimit is short, because the read only decides on advice.
const unwrittenTokenReadLimit = 10 * time.Second

// adviseUnwrittenToken adds a note to the first error only if a read confirms
// that the cluster still exists, matches the recorded UID, and lacks the new
// token. The note reports that the update ended before the token write. Skip
// the read if deletion has started or the run was cancelled,
// leaving time to save state.
func (u *clusterUpdate) adviseUnwrittenToken(ctx context.Context) {
	if !u.retag || goingAway(string(u.confirmation.state)) || interruptedRun(runOf(ctx)) {
		return
	}
	readCtx, cancel := outliveOperation(ctx, unwrittenTokenReadLimit)
	defer cancel()
	got := u.h.get(readCtx)
	if got.kind != clusterSame || goingAway(stateString(got.cluster.State)) || got.matchesClaim(u.h, u.token) {
		return
	}
	nameUnwrittenToken(u.resp.Diagnostics)
}

func nameUnwrittenToken(diags diag.Diagnostics) {
	for i, d := range diags {
		if d.Severity() != diag.SeverityError {
			continue
		}
		advised := diag.Diagnostic(diag.NewErrorDiagnostic(d.Summary(), d.Detail()+"\n\n"+unwrittenToken))
		if at, ok := d.(diag.DiagnosticWithPath); ok {
			advised = diag.WithPath(at.Path(), advised)
		}
		diags[i] = advised
		return
	}
}

const unwrittenToken = "The cluster's create token wasn't changed yet. It's written after every other change, " +
	"so the next apply that finishes them sets it."

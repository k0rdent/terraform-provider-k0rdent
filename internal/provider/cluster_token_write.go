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
)

// writeToken puts the configured create token on the cluster. It's the
// update's last request, and state already holds everything else, so a run
// killed before it leaves a token that state still matches. Nothing waits
// between this write and the end of the update.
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
	if written == nil {
		addAPIError(diags, "write the cluster's create token", answer, body, err)
		// The write can have landed all the same, so one read settles it now. A
		// token that read doesn't show is no proof later on, when another
		// deployment may have set it, so state doesn't keep it as a candidate.
		// After a refusal, a live token can only be another deployment's.
		if !neverLanded(*sends, answer, err) && u.readAfterTokenWrite(ctx).matchesClaim(u.h, u.token) {
			u.recordToken()
		}
		return
	}
	noteSent(ctx, "create token update")
	shown := uidOf(written.Uid) == u.h.uid && createTokenOf(&written.Tags) == u.token
	if statusOf(answer) == http.StatusAccepted || !shown {
		// The answer doesn't prove the token, so one read has to.
		if !u.confirmToken(ctx) {
			return
		}
	}
	u.recordToken()
}

// recoverBeforeToken waits for a failed cluster to come back, as an apply with
// no token to write does. The platform takes tags on a failed cluster, but the
// write permit doesn't, unless `on_failed` keeps the failure. The wait's error
// gives the platform's reason and what to do about it.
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

// readAfterTokenWrite reads the cluster even when the write used up the
// update's time or the run was cancelled, because state has to record a token
// that landed. The watched pin refuses another UID.
func (u *clusterUpdate) readAfterTokenWrite(ctx context.Context) clusterAnswer {
	readCtx, cancel := outliveOperation(ctx, time.Minute)
	defer cancel()
	return u.h.get(readCtx)
}

func (u *clusterUpdate) confirmToken(ctx context.Context) bool {
	got := u.readAfterTokenWrite(ctx)
	if got.kind == clusterSame && !got.matchesClaim(u.h, u.token) {
		u.resp.Diagnostics.AddError("The cluster doesn't show the new create token yet",
			"The platform took the token write, but a read right after it still showed the earlier token. "+
				"State records every other change. Apply the same configuration again. "+
				"It checks the token, and writes it if it's still missing.")
		return false
	}
	return confirmClusterClaim(ctx, u.h, got, u.token, &u.resp.Diagnostics)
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

// neverLanded reports whether a failed write surely changed nothing: it never
// went out, or it went out once and the platform refused it. After a resend,
// the attempt before it can have landed.
func neverLanded(sends int, answer *http.Response, err error) bool {
	status := statusOf(answer)
	refused := !unanswered(answer, err) && status/100 == 4 && status != http.StatusRequestTimeout
	return sends == 0 || sends == 1 && refused
}

// withoutAnswer is err, unless it's what the platform answered. The client
// returns a refusal as an error, and a refusal isn't a lost answer.
func withoutAnswer(err error) error {
	var answered *k0rdent.APIError
	if errors.As(err, &answered) {
		return nil
	}
	return err
}

// unwrittenTokenReadLimit is short, because the read only decides on advice.
const unwrittenTokenReadLimit = 10 * time.Second

// adviseUnwrittenToken says in the first error that the update ended before its
// token write. That holds only while the cluster is there, is this state's and
// doesn't have the new token, so a read has to show all three. A cluster this
// update already saw going away needs none, and a cancelled run gets none, to
// leave its time for saving state.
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

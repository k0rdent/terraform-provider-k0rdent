package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func clusterUpdateSettings(plan, state clusterModel) clusterModel {
	state.Timeouts = plan.Timeouts
	state.OnCreateTimeout = plan.OnCreateTimeout
	state.OnFailed = plan.OnFailed
	state.AdoptOnly = plan.AdoptOnly
	return state
}

func clusterUpdateResult(plan, state clusterModel) clusterModel {
	state = clusterUpdateSettings(plan, state)
	state.OnDestroyBusy = plan.OnDestroyBusy
	return state
}

type heldCluster struct {
	client  *k0rdent.ClientWithResponses
	target  clusterTarget
	id, uid string
}

type clusterReadKind uint8

const (
	clusterUnreadable clusterReadKind = iota
	clusterGone
	clusterUnbound
	clusterSame
	clusterAnother
	clusterNoUID
)

type clusterAnswer struct {
	kind      clusterReadKind
	cluster   *k0rdent.Cluster
	uid, held string
	response  *http.Response
	raw       []byte
	transport error
}

func (h heldCluster) get(ctx context.Context) clusterAnswer {
	got, err := h.client.GetClusterWithResponse(ctx, h.target.region, h.target.project, h.id, nil)
	if err != nil {
		return clusterAnswer{transport: err}
	}
	a := clusterAnswer{cluster: got.JSON200, held: h.uid, response: got.HTTPResponse, raw: got.Body}
	switch {
	case isNotFound(a.response, a.raw):
		a.kind = clusterGone
	case a.cluster != nil:
		a.uid = uidOf(a.cluster.Uid)
		switch {
		case h.uid == "":
			a.kind = clusterUnbound
		case a.uid == h.uid:
			a.kind = clusterSame
		case a.uid == "":
			a.kind = clusterNoUID
		default:
			a.kind = clusterAnother
		}
	}
	return a
}

func (a clusterAnswer) accepted() bool { return a.kind == clusterSame || a.kind == clusterUnbound }

func (a clusterAnswer) identityError(ctx context.Context, phase string) error {
	return &clusterIdentityError{phase: phase, answered: a.uid, held: a.held, written: writtenSoFar(ctx)}
}

func (h heldCluster) reader(phase string) stateRead[k0rdent.Cluster] {
	return func(ctx context.Context) (*k0rdent.Cluster, *http.Response, []byte, error) {
		return h.get(ctx).pollResult(ctx, phase)
	}
}

func (a clusterAnswer) pollResult(ctx context.Context, phase string) (*k0rdent.Cluster, *http.Response, []byte, error) {
	if a.kind == clusterAnother || a.kind == clusterNoUID {
		return nil, a.response, a.raw, a.identityError(ctx, phase)
	}
	return a.cluster, a.response, a.raw, a.transport
}

type clusterPlanReadKey struct{}

type clusterPlanRead struct {
	cluster heldCluster
	answer  clusterAnswer
}

func withClusterPlanRead(ctx context.Context) context.Context {
	if ctx.Value(clusterPlanReadKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, clusterPlanReadKey{}, &clusterPlanRead{})
}

// The replacement guard runs after the resource's ModifyPlan, under the same
// snapshot. Apply reads again to prove the identity before it acts.
func readPlannedCluster(ctx context.Context, h heldCluster) clusterAnswer {
	read, ok := ctx.Value(clusterPlanReadKey{}).(*clusterPlanRead)
	if !ok {
		return h.get(ctx)
	}
	if read.cluster != h {
		*read = clusterPlanRead{h, h.get(ctx)}
	}
	return read.answer
}

type clusterNowRead func(context.Context) (clusterNow, error)

func (h heldCluster) nowReader(policy func(context.Context, clusterAnswer) (clusterNow, error)) clusterNowRead {
	return func(ctx context.Context) (clusterNow, error) {
		a := h.get(ctx)
		if a.kind == clusterUnreadable {
			return clusterNow{}, a.readError()
		}
		return policy(ctx, a)
	}
}

func (a clusterAnswer) readError() error {
	if a.transport != nil {
		return a.transport
	}
	if err := k0rdent.CheckResponse(a.response, a.raw); err != nil {
		return err
	}
	return answeredWithout(a.response, nameCluster)
}

func (a clusterAnswer) snapshot() clusterNow {
	if a.cluster == nil {
		return clusterNow{}
	}
	return snapshotOfCluster(*a.cluster)
}

func (h heldCluster) withResendConfirm(ctx context.Context, read clusterNowRead, absent string) context.Context {
	if h.uid == "" {
		return ctx
	}
	return confirmBeforeResend(ctx, func(ctx context.Context) error {
		now, err := read(ctx)
		if err == nil && !now.found {
			return errors.New(absent)
		}
		return err
	})
}

func (r *clusterResource) projectAnswer(ctx context.Context, target clusterTarget, a clusterAnswer, prior clusterModel, phase string, action apiCall) (clusterModel, bool, diag.Diagnostics) {
	var diags diag.Diagnostics
	switch a.kind {
	case clusterGone:
		return clusterModel{}, false, nil
	case clusterUnreadable:
		addAPIError(&diags, action, a.response, a.raw, a.transport)
		return clusterModel{}, false, diags
	case clusterAnother, clusterNoUID:
		diags.AddError("Could not confirm the cluster's identity", a.identityError(ctx, phase).Error())
		return clusterModel{}, true, diags
	}
	got, diags := r.model(ctx, target, *a.cluster, prior)
	return got, true, diags
}

// trackSent starts the record of what one apply sends, so a refusal after a
// write says what went out.
func trackSent(ctx context.Context) context.Context {
	return context.WithValue(ctx, sentKey{}, new([]string))
}

func noteSent(ctx context.Context, what string) {
	if sent, ok := ctx.Value(sentKey{}).(*[]string); ok && !slices.Contains(*sent, what) {
		*sent = append(*sent, what)
	}
}

// sentBeforeError adds what the apply already sent to any error that stops it
// after a write, since a read or wait error alone reads as if nothing went out.
// An identity refusal already says it.
func sentBeforeError(ctx context.Context, diags *diag.Diagnostics) {
	sent, ok := ctx.Value(sentKey{}).(*[]string)
	if !ok || len(*sent) == 0 || !diags.HasError() {
		return
	}
	said := writtenSoFar(ctx)
	for _, d := range *diags {
		if strings.Contains(strings.Join(strings.Fields(d.Detail()), " "), said) {
			return
		}
	}
	diags.AddWarning("Part of the update was sent", said+" Plan again.")
}

type clusterIdentityError struct {
	phase, answered, held string
	// written is what the apply had sent when the read refused, as writtenSoFar says it.
	written string
}

func (e *clusterIdentityError) Error() string {
	if e.held == "" && e.answered == "" {
		return fmt.Sprintf("the cluster %s returned no UID, and the create's answer named none. %s Plan again", e.phase, e.written)
	}
	if e.held == "" {
		return fmt.Sprintf("the cluster %s returned UID %q without this configuration's create token, and the create's answer named no UID. %s Plan again", e.phase, e.answered, e.written)
	}
	if e.answered == "" {
		return fmt.Sprintf("the cluster %s returned no UID, but state holds %q. %s Plan again", e.phase, e.held, e.written)
	}
	return fmt.Sprintf("the cluster %s returned UID %q, but state holds %q. %s Plan again", e.phase, e.answered, e.held, e.written)
}

package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func clusterUpdateSettings(plan, state clusterModel) clusterModel {
	state.Timeouts = plan.Timeouts
	state.OnCreateTimeout = plan.OnCreateTimeout
	state.AdoptUID = plan.AdoptUID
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
	target    clusterTarget
	kind      clusterReadKind
	cluster   *cluster.Observation
	uid, held string
	response  *http.Response
	raw       []byte
	transport error
	// refused reports a body the identity checks refused: another ID, scope
	// or receipt. Unlike a read that got no answer, it shows another object.
	refused bool
}

func (h heldCluster) get(ctx context.Context) clusterAnswer {
	reader := cluster.Client{Wire: h.client.ClientInterface}
	got, response, raw, err := sdkResult(reader.GetCluster(ctx, h.target.region, h.target.project, h.id, nil))
	if err != nil {
		return clusterAnswer{transport: err}
	}
	if got != nil && got.Id == h.id {
		check := ctx
		if h.uid != "" && uidOf(got.Uid) != h.uid {
			// Preserve the typed missing and changed UID verdicts below.
			check = watchPin(ctx, nil)
		}
		if err := checkWire(check, h.target, h.id, raw, response); err != nil {
			return clusterAnswer{transport: err, refused: true}
		}
	}
	if got != nil && got.Id != h.id && h.uid != "" && watchedPin(ctx) != nil {
		return clusterAnswer{transport: errors.New("the cluster returned a different ID"), refused: true}
	}
	return h.classifyAnswer(clusterAnswer{cluster: got, response: response, raw: raw})
}

func (h heldCluster) classifyAnswer(a clusterAnswer) clusterAnswer {
	a.target, a.held = h.target, h.uid
	switch {
	case isNotFound(a.response, a.raw):
		a.kind = clusterGone
	case a.cluster != nil:
		a.uid = uidOf(a.cluster.Uid)
		switch {
		case a.held == "":
			a.kind = clusterUnbound
		case a.uid == a.held:
			a.kind = clusterSame
		case a.uid == "":
			a.kind = clusterNoUID
		default:
			a.kind = clusterAnother
		}
	}
	return a
}

func (a clusterAnswer) matchesClaim(h heldCluster, token string) bool {
	return a.kind == clusterSame && a.cluster.Id == h.id && token == createTokenOf(presentMap(a.cluster.Tags))
}

const planAgain = " Plan again."

func confirmClusterClaim(ctx context.Context, h heldCluster, a clusterAnswer, token string, ds *diag.Diagnostics) bool {
	if a.matchesClaim(h, token) {
		return true
	}
	switch a.kind {
	case clusterSame:
		if a.cluster.Id == h.id {
			ds.AddError("Could not confirm the cluster's create token", "The cluster no longer reports the configured create token. "+writtenSoFar(ctx)+planAgain)
			return false
		}
	case clusterUnreadable:
		addAPIError(ds, "read the cluster claimed by the create token", a.response, a.raw, a.transport)
		return false
	}
	addClusterIdentityError(ctx, ds)
	return false
}

func (a clusterAnswer) accepted() bool { return a.kind == clusterSame || a.kind == clusterUnbound }

func (a clusterAnswer) identityError(ctx context.Context, phase string) error {
	return &clusterIdentityError{phase: phase, answered: a.uid, held: a.held, written: writtenSoFar(ctx)}
}

func (h heldCluster) reader(phase string) stateRead[cluster.Observation] {
	return func(ctx context.Context) (*cluster.Observation, *http.Response, []byte, error) {
		return h.get(ctx).pollResult(ctx, phase)
	}
}

func (a clusterAnswer) pollResult(ctx context.Context, phase string) (*cluster.Observation, *http.Response, []byte, error) {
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
	return context.WithValue(ctx, clusterPlanReadKey{}, &clusterPlanRead{})
}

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

const warningReadLimit = 5 * time.Second

// readClusterForWarning reads a cluster for a plan that needs the answer only
// for a warning. It gets one short attempt, and a failure isn't kept, so a
// later check in the same plan still does its own full read.
func readClusterForWarning(ctx context.Context, h heldCluster) clusterAnswer {
	read, ok := ctx.Value(clusterPlanReadKey{}).(*clusterPlanRead)
	if ok && read.cluster == h {
		return read.answer
	}
	ctx, cancel := context.WithTimeout(withoutResend(ctx), warningReadLimit)
	defer cancel()
	a := h.get(ctx)
	if ok && a.accepted() {
		*read = clusterPlanRead{h, a}
	}
	return a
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

func (a clusterAnswer) deleting() bool {
	return a.cluster != nil && stateString(a.cluster.State) == string(k0rdent.ClusterStateDeleting)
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

func trackSent(ctx context.Context) context.Context {
	return context.WithValue(ctx, sentKey{}, new([]string))
}

func noteSent(ctx context.Context, what string) {
	if sent, ok := ctx.Value(sentKey{}).(*[]string); ok && !slices.Contains(*sent, what) {
		*sent = append(*sent, what)
	}
}

func wroteSomething(ctx context.Context) bool {
	sent, ok := ctx.Value(sentKey{}).(*[]string)
	return ok && sent != nil && len(*sent) != 0
}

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
	diags.AddWarning("Part of the update was sent", said+planAgain)
}

type clusterIdentityError struct {
	phase, answered, held string
	field                 string
	written               string
}

func (e *clusterIdentityError) returnedNoUID() bool {
	return e.answered == "" && e.field == ""
}

func (e *clusterIdentityError) Error() string {
	if e.field != "" {
		return fmt.Sprintf("the cluster %s returned a different %s. %s Plan again", e.phase, e.field, e.written)
	}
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

func addClusterIdentityError(ctx context.Context, diags *diag.Diagnostics) {
	diags.AddError("Could not confirm the cluster's identity", writtenSoFar(ctx)+planAgain)
}

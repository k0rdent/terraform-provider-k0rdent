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
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

type groupScaleAttempt struct {
	targets        instancegroup.PoolTargets
	fits           func(context.Context, *instancegroup.Group) error // checks the live group before each send
	previousReason *string
	blocked        string // the state that refused the scale
	unanswered     bool   // a send got no answer, so the platform can still carry it out
}

func (g heldGroup) scaleOnce(ctx context.Context, body k0rdent.InstanceGroupScaleRequest, scale *groupScaleAttempt) diag.Diagnostics {
	var diags diag.Diagnostics
	if err := g.sendScale(ctx, body, scale); err != nil {
		addAdvisedError(&diags, "Could not scale the instance group", scaleAdvice(err, scale.blocked), err)
	}
	return diags
}

// sendScale sends body and waits to retry after a lifecycle 409. It retries a
// 503 only during the provisional window because the error can persist.
func (g heldGroup) sendScale(ctx context.Context, body k0rdent.InstanceGroupScaleRequest, scale *groupScaleAttempt) error {
	ctx = k0rdent.WithRequestOperation(ctx, "scaleInstanceGroup")
	ctx = withPermit(ctx, func(ctx context.Context) error { return g.permitScale(ctx, scale) })
	var admitted bool
	return awaitAdmitted(ctx, g.r.meta.Wait, "the instance group to admit the scale",
		func(ctx context.Context) (*http.Response, []byte, error) {
			result, sendErr := managedWrite(ctx, func(ctx context.Context) (behavior.Result[instancegroup.Group], error) {
				return g.r.meta.instanceGroupScope().Client.ScaleInstanceGroup(ctx, g.target.region, g.target.project, g.held.id, body)
			})
			admitted = result.Decoded()
			resp, raw, err := sdkHTTPResult(result.Answer, sendErr)
			scale.unanswered = scale.unanswered || scaleUnanswered(resp, err)
			return resp, raw, err
		},
		func(ctx context.Context, resp *http.Response, raw []byte) (bool, *k0rdent.APIError, error) {
			if admitted {
				return true, nil, nil
			}
			return g.checkGroupScaleAdmission(ctx, body, scale, groupScaleReply{response: resp, raw: raw})
		})
}

// scaleUnanswered reports a scale request whose outcome is unknown. A check
// that stops the request, or a token that never came, means nothing was sent.
func scaleUnanswered(resp *http.Response, err error) bool {
	if err != nil {
		var stopped sendRefused
		return !errors.As(err, &stopped) && !errors.Is(err, errAdmissionBusy) && !errors.Is(err, k0rdent.ErrTokenMint)
	}
	if resp == nil {
		return true
	}
	switch resp.StatusCode {
	case http.StatusRequestTimeout, http.StatusBadGateway, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// permitScale runs before every send. Another group can take over the ID, and
// another operation can change the pools, while the provider waits to send.
func (g heldGroup) permitScale(ctx context.Context, scale *groupScaleAttempt) error {
	group, err := g.scaleTarget(ctx)
	if err != nil {
		return sendRefused{err}
	}
	// A competing operation may have settled between a refusal and this send.
	scale.previousReason = new(reasonString(group.StateReason))
	if scale.fits != nil {
		if err := scale.fits(ctx, group); err != nil {
			return sendRefused{err}
		}
	}
	return nil
}

func (g heldGroup) scaleTarget(ctx context.Context) (*instancegroup.Group, error) {
	if g.held.uid == "" {
		return nil, errMissingHeldUID(scopedImportID(g.target)("<id>"), "id")
	}
	group, err := g.r.readGroupForScale(ctx, g.target, g.held.id)
	switch {
	case err != nil:
		return nil, err
	case group == nil:
		return nil, fmt.Errorf("the instance group %q disappeared before the scale", g.held.id)
	case group.Id != g.held.id:
		return nil, fmt.Errorf("the platform answered with instance group %q", group.Id)
	}
	if moved := g.held.check(instanceGroupKind, uidOf(group.Uid)); moved != nil {
		return nil, fmt.Errorf("the instance group changed identity before the scale: %w", moved)
	}
	if groupIs(group, k0rdent.InstanceGroupStateUpdating) {
		return nil, errAdmissionBusy
	}
	return group, nil
}

type groupScaleReply struct {
	response *http.Response
	raw      []byte
}

func (g heldGroup) checkGroupScaleAdmission(ctx context.Context, body k0rdent.InstanceGroupScaleRequest, scale *groupScaleAttempt, answer groupScaleReply) (bool, *k0rdent.APIError, error) {
	var refusal *k0rdent.APIError
	if !errors.As(k0rdent.CheckResponse(answer.response, answer.raw), &refusal) {
		return false, nil, answeredWithout(answer.response, instanceGroupKind)
	}
	switch {
	case refusal.StatusCode == http.StatusUnprocessableEntity && g.confirmedGroupScale(ctx, body):
		return true, nil, nil
	case refusal.StatusCode == http.StatusServiceUnavailable:
		logScaleRetry(ctx, g.held.id, refusal)
		return false, refusal, provisionalFailure{err: refusal}
	case isLifecycleConflict(refusal):
		var err error
		scale.blocked, err = g.checkGroupScaleConflict(ctx, refusal)
		if err != nil {
			return false, nil, err
		}
	default:
		return false, nil, refusal
	}
	logScaleRetry(ctx, g.held.id, refusal)
	return false, refusal, nil
}

func (g heldGroup) checkGroupScaleConflict(ctx context.Context, refusal *k0rdent.APIError) (string, error) {
	group, err := g.r.readGroupForScale(ctx, g.target, g.held.id)
	if err != nil {
		return "", err
	}
	if group == nil {
		return "", refusal
	}
	state, reported := instanceGroupStates.stateOf(group)
	if !reported {
		return "", refusal
	}
	switch k0rdent.InstanceGroupState(state) {
	case k0rdent.InstanceGroupStateActive, k0rdent.InstanceGroupStateCreating, k0rdent.InstanceGroupStateUpdating:
		return "", nil
	case k0rdent.InstanceGroupStateFailed, k0rdent.InstanceGroupStateDeleting, k0rdent.InstanceGroupStateDeleted:
		return state, refusal
	default:
		return "", unknownStateError(instanceGroupKind, state)
	}
}

func (g heldGroup) confirmedGroupScale(ctx context.Context, body k0rdent.InstanceGroupScaleRequest) bool {
	requested := derefOrNil(body.NodePools)
	if len(requested) == 0 || g.held.uid == "" {
		return false
	}
	group, _, _, err := g.r.reader(g.target, g.held.id)(ctx)
	if err != nil || group == nil || group.State == nil || group.NodePools == nil {
		return false
	}
	switch *group.State {
	case k0rdent.InstanceGroupStateActive, k0rdent.InstanceGroupStateUpdating:
	default:
		return false
	}
	if uidOf(group.Uid) != g.held.uid {
		return false
	}
	pools := make(map[string]instancegroup.NodePool, len(group.NodePools))
	for _, pool := range group.NodePools {
		pools[pool.NodePool] = pool
	}
	for _, want := range requested {
		pool, ok := pools[want.NodePool]
		held, reported := pool.HeldCount()
		if !ok || !reported || pool.DesiredCount != int64(want.Size) || held != int64(want.Size) {
			return false
		}
	}
	return true
}

func logScaleRetry(ctx context.Context, id string, refusal *k0rdent.APIError) {
	tflog.Info(ctx, "the platform has not admitted the instance group scale yet, retrying", map[string]any{
		nameInstanceGroup: id,
		"operation_id":    refusal.Attempt.ID,
		nameAttempt:       refusal.Attempt.Number,
		nameStatus:        refusal.StatusCode,
		"request_id":      refusal.RequestID,
	})
}

func isLifecycleConflict(e *k0rdent.APIError) bool {
	return e.StatusCode == http.StatusConflict && onlyReasons(e, conflictInUse, conflictState)
}

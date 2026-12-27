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

// A lifecycle 409 is waited out. A 503 is tolerated only for the provisional window, since some never clear.
func (g heldGroup) scaleOnce(ctx context.Context, body k0rdent.InstanceGroupScaleRequest, scale *groupScaleAttempt) diag.Diagnostics {
	var diags diag.Diagnostics

	ctx = k0rdent.WithRequestOperation(ctx, "scaleInstanceGroup")
	var admitted bool
	blocked, attempt := "", 0
	err := awaitAdmitted(ctx, g.r.meta.Wait, "the instance group to admit the scale",
		func(ctx context.Context) (*http.Response, []byte, error) {
			attempt++
			// The mandatory write permit verifies ownership on every send.
			// An explicit held UID also lets the resend refresh its scale observation.
			if g.held.uid != "" {
				if err := g.confirmScaleResend(ctx, attempt, scale); err != nil {
					return nil, nil, sendRefused{err}
				}
			}
			result, sendErr := g.sendGroupScaleRequest(ctx, body, scale)
			scale.refused = !result.Decoded() && (statusOf(result.Answer.HTTP) == http.StatusConflict ||
				statusOf(result.Answer.HTTP) == http.StatusUnprocessableEntity)
			admitted = result.Decoded()
			if admitted {
				scale.accepted = &result.Value
			}
			return sdkHTTPResult(result.Answer, sendErr)
		},
		func(ctx context.Context, resp *http.Response, raw []byte) (bool, *k0rdent.APIError, error) {
			if admitted {
				return true, nil, nil
			}
			return g.checkGroupScaleAdmission(ctx, body, scale, groupScaleReply{response: resp, raw: raw}, &blocked)
		})
	if err == nil {
		return diags
	}
	addAdvisedError(&diags, "Could not scale the instance group", scaleAdvice(err, blocked), err)
	return diags
}

func (g heldGroup) sendGroupScaleRequest(ctx context.Context, body k0rdent.InstanceGroupScaleRequest, scale *groupScaleAttempt) (behavior.Result[instancegroup.Group], error) {
	return managedWrite(ctx, func(ctx context.Context) (behavior.Result[instancegroup.Group], error) {
		if scale.recordRequest != nil {
			if err := scale.recordRequest(ctx); err != nil {
				return behavior.Result[instancegroup.Group]{}, err
			}
		}
		return g.r.meta.instanceGroupScope().Client.ScaleInstanceGroup(ctx, g.target.region, g.target.project, g.held.id, body)
	})
}

type groupScaleReply struct {
	response *http.Response
	raw      []byte
}

func (g heldGroup) checkGroupScaleAdmission(ctx context.Context, body k0rdent.InstanceGroupScaleRequest, scale *groupScaleAttempt, answer groupScaleReply, blocked *string) (bool, *k0rdent.APIError, error) {
	var refusal *k0rdent.APIError
	if !errors.As(k0rdent.CheckResponse(answer.response, answer.raw), &refusal) {
		return false, nil, answeredWithout(answer.response, instanceGroupKind)
	}
	switch {
	case continueRetriedGroupScale(scale, refusal):
		return true, nil, nil
	case !scale.strict && refusal.StatusCode == http.StatusUnprocessableEntity && g.confirmedGroupScale(ctx, body):
		return true, nil, nil
	case refusal.StatusCode == http.StatusServiceUnavailable:
		logScaleRetry(ctx, g.held.id, refusal)
		return false, refusal, provisionalFailure{err: refusal}
	case isLifecycleConflict(refusal):
		var err error
		*blocked, err = g.checkGroupScaleConflict(ctx, refusal)
		if err != nil {
			return false, nil, err
		}
	default:
		return false, nil, refusal
	}
	logScaleRetry(ctx, g.held.id, refusal)
	return false, refusal, nil
}

// A refused resend ends admission retries. Settlement saves the refusal
// before reading the result, including when the read is interrupted.
func continueRetriedGroupScale(scale *groupScaleAttempt, refusal *k0rdent.APIError) bool {
	if !scale.strict || scale.receipt.Stage != scaleRequested ||
		(refusal.StatusCode != http.StatusConflict && refusal.StatusCode != http.StatusUnprocessableEntity) {
		return false
	}
	scale.receipt.ResendRefused = true
	return true
}

func (g heldGroup) confirmScaleResend(ctx context.Context, attempt int, scale *groupScaleAttempt) error {
	if g.held.uid == "" {
		return errMissingHeldUID(scopedImportID(g.target)("<id>"), "id")
	}
	if attempt == 1 {
		return nil
	}
	group, err := g.r.readGroupForScale(ctx, g.target, g.held.id)
	if err != nil {
		return err
	}
	if group == nil {
		return fmt.Errorf("the instance group %q disappeared before the scale resend", g.held.id)
	}
	if moved := g.held.check(instanceGroupKind, uidOf(group.Uid)); moved != nil {
		return fmt.Errorf("the instance group changed identity before the scale resend: %w", moved)
	}
	// A competing operation may have settled between the refusal and resend.
	scale.previousReason = new(reasonString(group.StateReason))
	return nil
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

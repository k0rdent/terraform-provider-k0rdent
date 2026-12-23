package provider

import (
	"context"
	"errors"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

func (g heldGroup) groupScalePermit(before groupScaleObservation) writePermit {
	return func(ctx context.Context) error {
		group, err := g.r.readGroupForScale(ctx, g.target, g.held.id)
		if err != nil {
			return err
		}
		live, ok := observeGroupScale(group)
		if !ok || !before.matches(live) {
			return errGroupScaleChanged
		}
		return nil
	}
}

func (g heldGroup) sendVerifiedGroupScale(ctx context.Context, before groupScaleObservation, request k0rdent.InstanceGroupScaleRequest) (*instancegroup.Group, error) {
	if (len(derefOrNil(request.NodePools)) == 0) == (len(derefOrNil(request.InstancesToDelete)) == 0) {
		return nil, errors.New("instance group scale requires pool targets or instance IDs")
	}
	ctx = withPermit(ctx, g.groupScalePermit(before))
	result, err := managedWrite(ctx, func(ctx context.Context) (behavior.Result[instancegroup.Group], error) {
		return g.r.meta.instanceGroupScope().Client.ScaleInstanceGroup(ctx, g.target.region, g.target.project, g.held.id, request)
	})
	if err != nil {
		return nil, err
	}
	if !result.Decoded() {
		return nil, answeredWithout(result.Answer.HTTP, instanceGroupKind)
	}
	return &result.Value, nil
}

package provider

import (
	"context"
	"errors"
	"maps"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

func (g heldGroup) applyNamedGroupShrink(ctx context.Context, plan instanceGroupModel,
	current *instancegroup.Group, receipt groupShrinkReceipt, private privateWriter) error {
	var diags diag.Diagnostics
	want := instanceGroupPoolsFrom(ctx, plan.NodePool, &diags)
	if diags.HasError() || !maps.Equal(want, receipt.Wanted) || g.held.uid == "" || g.held.uid != receipt.Snapshot.UID {
		return errGroupScaleChanged
	}
	if current == nil {
		var err error
		current, err = g.r.readGroupForScale(ctx, g.target, g.held.id)
		if err != nil {
			return err
		}
	}
	checked, err := receipt.inspect(g.held, current)
	if err != nil {
		return err
	}
	if err := storeNamedGroupShrink(ctx, private, checked); err != nil {
		return err
	}
	if checked.Stage == scaleReleaseVerifying || checked.Admission.Execution != "" {
		return g.waitForNamedGroupShrink(ctx, checked, private)
	}

	ids := sortedKeys(receipt.Removed)
	if err := g.verifyPlannedReleaseHosts(ctx, receipt, ids); err != nil {
		return err
	}
	return g.requestNamedGroupRelease(ctx, receipt.Snapshot, checked, ids, private)
}

func (g heldGroup) requestNamedGroupRelease(ctx context.Context, live groupScaleObservation, checked groupShrinkReceipt, ids []string, private privateWriter) error {
	checked.Stage = scaleReleaseRequested
	if err := storeNamedGroupShrink(ctx, private, checked); err != nil {
		return err
	}
	answer, err := g.sendVerifiedGroupScale(ctx, live, k0rdent.InstanceGroupScaleRequest{InstancesToDelete: &ids})
	if err != nil {
		return err
	}
	checked.Admission = groupScaleAccepted(g.held, answer, checked.Expected)
	if err := storeNamedGroupShrink(ctx, private, checked); err != nil {
		return err
	}
	return g.waitForNamedGroupShrink(ctx, checked, private)
}

func (g heldGroup) refreshNamedGroupShrink(ctx context.Context, group *instancegroup.Group, receipt groupShrinkReceipt, resp *resource.ReadResponse) {
	checked, err := receipt.inspect(g.held, group)
	if err != nil {
		return
	}
	if checked.Stage == scaleReleaseVerifying {
		done, err := g.verifyReleasedGroupHosts(ctx, checked)
		if err == nil && done {
			resp.Diagnostics.Append(groupShrinkKey.clear(ctx, resp.Private)...)
			return
		}
	}
	resp.Diagnostics.Append(groupShrinkKey.set(ctx, resp.Private, checked)...)
}

func (g heldGroup) waitForNamedGroupShrink(ctx context.Context, receipt groupShrinkReceipt, private privateWriter) error {
	if receipt.Stage != scaleReleaseVerifying {
		_, err := g.r.waitForSettled(ctx, g.target, g.held.id, func(group *instancegroup.Group) error {
			checked, err := receipt.inspect(g.held, group)
			if err != nil {
				return err
			}
			receipt = checked
			return storeNamedGroupShrink(ctx, private, receipt)
		})
		if err != nil {
			return err
		}
	}
	if receipt.Stage != scaleReleaseVerifying {
		return errGroupScaleChanged
	}
	// Membership can lag the group snapshot while the release is finishing.
	if err := waitFor(ctx, g.r.meta.Wait, "the named instances to leave the group", func(ctx context.Context) (bool, error) {
		return g.verifyReleasedGroupHosts(ctx, receipt)
	}); err != nil {
		return err
	}
	if diags := groupShrinkKey.clear(ctx, private); diags.HasError() {
		return errors.New(diags.Errors()[0].Detail())
	}
	return nil
}

package provider

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func (u *clusterUpdate) checkWriteBase(ctx context.Context, live cluster.Observation) error {
	version, upgrading := ctx.Value(clusterVersionBaseKey{}).(clusterVersionBase)
	if !upgrading {
		version = u.versionBase()
	}
	binding := deref(live.ClusterType)
	if err := version.check(binding); err != nil {
		return err
	}
	if ctx.Value(clusterUpgradeRequestKey{}) == true {
		if version.atTarget(binding) {
			return errClusterUpgradeSatisfied
		}
		if err := u.checkKeptPoolSets(ctx, live); err != nil {
			return err
		}
	}
	counts := live.SettledSizes().ByID
	base := upgradePoolBaseFrom(ctx)
	scale, scaling := ctx.Value(scaleRequestKey{}).(scaleCheck)
	if err := u.checkSavedPoolMembership(counts); err != nil {
		return err
	}
	if err := u.checkSavedPoolWrite(counts, base, scale, scaling); err != nil {
		return err
	}
	if err := checkScaleCounts(ctx, live); err != nil {
		return err
	}
	if err := u.checkPoolMetadataBase(ctx, live); err != nil {
		return err
	}
	if !u.hasSavedPlanBase() {
		return nil
	}
	if md, ok := ctx.Value(clusterMetadataPatchKey{}).(metadataFields); ok {
		return u.checkMetadataBase(ctx, live, md)
	}
	if err := checkScaleBase(ctx, live); err != nil {
		return err
	}
	if scaling {
		return u.skipSatisfiedScaleTargets(scale, counts, base)
	}
	return nil
}

func (u *clusterUpdate) checkSavedPoolWrite(counts map[string]int64, base *upgradePoolBase, scale scaleCheck, scaling bool) error {
	if base != nil {
		return base.check(counts, scale)
	}
	if scaling {
		return checkSavedPoolPresence(u.savedPoolIDs, counts)
	}
	return nil
}

func (u *clusterUpdate) skipSatisfiedScaleTargets(scale scaleCheck, counts map[string]int64, base *upgradePoolBase) error {
	if base == nil && len(u.addedPools) == 0 {
		return nil
	}
	var remaining k0rdent.ClusterScaleRequest
	for _, target := range scale.request.NodePools {
		if live, present := counts[target.Id]; present && live == int64(target.NodeCount) && u.canSkipScaleTarget(base, scale, target.Id, live) {
			continue
		}
		remaining.NodePools = append(remaining.NodePools, target)
	}
	if len(remaining.NodePools) != len(scale.request.NodePools) {
		return satisfiedScalePools{remaining: remaining}
	}
	return nil
}

func (u *clusterUpdate) canSkipScaleTarget(base *upgradePoolBase, scale scaleCheck, id string, count int64) bool {
	if base != nil && scale.sent != nil && *scale.sent && base.recordSize(id, count) {
		return true
	}
	return slices.ContainsFunc(u.addedPools, func(pool savedPoolCount) bool { return pool.id == id })
}

// The existing resize path may re-read counts after a metadata write.
// Check the exact counts it used to build the request before each send.
func checkScaleBase(ctx context.Context, live cluster.Observation) error {
	base, bound := ctx.Value(clusterScaleBaseKey{}).(map[string]int)
	scale, scaling := ctx.Value(scaleRequestKey{}).(scaleCheck)
	if !bound || !scaling {
		return nil
	}
	counts := live.SettledSizes().ByID
	for _, pool := range scale.request.NodePools {
		before, recorded := base[pool.Id]
		current, known := counts[pool.Id]
		if recorded && known && stalePoolBase(int64(pool.NodeCount), int64(before), current) {
			return staleClusterPool(pool.Id)
		}
	}
	return nil
}

func stalePoolBase(target, before, current int64) bool {
	return target != before && current != before && current != target
}

func (u *clusterUpdate) checkMetadataBase(ctx context.Context, live cluster.Observation, md metadataFields) error {
	if md.DisplayName != nil && deref(live.DisplayName) != u.prior.DisplayName.ValueString() && deref(live.DisplayName) != *md.DisplayName {
		return staleClusterField(nameDisplayName)
	}
	if md.Description != nil && deref(live.Description) != u.prior.Description.ValueString() && deref(live.Description) != *md.Description {
		return staleClusterField(nameDescription)
	}
	if md.Tags != nil {
		before, diags := optionalStringMap(ctx, u.prior.metadata().sent())
		if diags.HasError() {
			return errors.New("could not read the saved tags. Plan again before changing tags")
		}
		// Compare tenant tags only. The ownership permit checks the provider's
		// receipt and token independently.
		got := tagAnswerOfRequired(live.Tags).tags
		if !maps.Equal(got, tagAnswerOf(before).tags) && !maps.Equal(got, tagAnswerOf(md.Tags).tags) {
			return staleClusterField("tags")
		}
	}
	return nil
}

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
	if tags, ok := ctx.Value(clusterTokenPatchKey{}).(map[string]string); ok {
		return checkTokenBase(live, tags)
	}
	version, upgrading := ctx.Value(clusterVersionBaseKey{}).(clusterVersionBase)
	if !upgrading {
		version = u.versionBase()
	}
	binding := deref(live.ClusterType)
	if err := version.check(ctx, live); err != nil {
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
	if err := u.checkSavedPoolMembership(live); err != nil {
		return err
	}
	if err := u.checkSavedPoolWrite(counts, base, scale, scaling); err != nil {
		return err
	}
	if err := checkScaleCounts(ctx, live); err != nil {
		return err
	}
	if err := u.checkPlannedPools(ctx, live); err != nil {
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
	if scaling {
		return u.skipSatisfiedScaleTargets(scale, live, base)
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

// skipSatisfiedScaleTargets takes a pool that already has its planned size out
// of the request, because the platform refuses a request that names one. The
// operation that ran at the plan can get a pool there while the request waits.
func (u *clusterUpdate) skipSatisfiedScaleTargets(scale scaleCheck, live cluster.Observation, base *upgradePoolBase) error {
	counts, landed := live.SettledSizes().ByID, u.running.isLastOf(live)
	if base == nil && len(u.addedPools) == 0 && !landed {
		return nil
	}
	var remaining k0rdent.ClusterScaleRequest
	for _, target := range scale.request.NodePools {
		if count, present := counts[target.Id]; present && count == int64(target.NodeCount) && (landed || u.canSkipScaleTarget(base, scale, target.Id, count)) {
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
		// Compare tenant tags only. The provider's own tag isn't the user's to change.
		got := tagAnswerOfRequired(live.Tags).tags
		if !maps.Equal(got, tagAnswerOf(before).tags) && !maps.Equal(got, tagAnswerOf(md.Tags).tags) {
			return staleClusterField("tags")
		}
	}
	return nil
}

// checkTokenBase refuses the token write when the cluster's other tags moved
// since the read it was built from, because a tag write replaces them all.
func checkTokenBase(live cluster.Observation, tags map[string]string) error {
	if !maps.Equal(tagAnswerOfRequired(live.Tags).tags, tagAnswerOfRequired(tags).tags) {
		return staleClusterField("tags")
	}
	return nil
}

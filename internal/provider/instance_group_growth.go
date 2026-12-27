package provider

import (
	"context"
	"errors"
	"maps"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

type groupScaleStage string

const (
	scaleRequested           groupScaleStage = "requested"
	scaleSettledShort        groupScaleStage = "settled-short"
	scaleCorrectionRequested groupScaleStage = "correction-requested"
	scaleCorrected           groupScaleStage = "corrected"
	scaleFollowOnRequested   groupScaleStage = "follow-on-requested"
	scaleReleasePlanned      groupScaleStage = "release-planned"
	scaleReleaseRequested    groupScaleStage = "release-requested"
	scaleReleaseVerifying    groupScaleStage = "release-verifying"
)

// groupGrowthReceipt records the last verified boundary in the growth protocol.
//
//	Stage                 Evidence                           Verified exit
//	requested             Starting snapshot, targets,        Updating at targets: pin execution and wait on apply.
//	                      admission when known               Active at targets: retire if full, record if short.
//	settled-short         Exact short snapshot, targets      Apply can correct to observed held counts.
//	correction-requested  Short snapshot, targets            Active with only desired counts corrected: record corrected.
//	corrected             Exact corrected snapshot, targets  Apply can accept held counts or request remaining growth.
//	follow-on-requested   Corrected start, remaining targets Same checks as requested, with a new admission.
//	                      and admission when known
//	settled-complete      Verified active target and counts   Retire the receipt on apply or refresh.
//
// A missing response can leave an unchanged prewrite snapshot. Only that exact
// revision can authorize sending again, and only before an admission is known.
// A refused resend keeps the request stage but requires a verified live result.
type groupGrowthReceipt struct {
	Stage         groupScaleStage
	Before        groupScaleObservation
	Targets       map[string]int64
	Admission     groupScaleAdmission
	ResendRefused bool `json:",omitempty"`
}

var groupGrowthKey = privateKey[groupGrowthReceipt]{name: "instance_group_growth", what: "the instance group growth receipt"}

var errGroupGrowthResendRefused = errors.New("the growth resend was refused and the result could not be verified")

func growthTargetSizes(targets instancegroup.PoolTargets) map[string]int64 {
	sizes := make(map[string]int64, targets.Len())
	for _, target := range derefOrNil(targets.ScaleUpRequest().NodePools) {
		sizes[target.NodePool] = int64(target.Size)
	}
	return sizes
}

func (c groupGrowthReceipt) canTrackRequest() bool {
	tracked := c.Before.UID != ""
	for id, size := range c.Targets {
		pool := c.Before.Pools[id]
		tracked = tracked && pool.Observed && pool.Held == pool.Desired && size > pool.Held
	}
	return tracked
}

func (c groupGrowthReceipt) correction() (groupScaleObservation, map[string]int64) {
	expected := c.Before
	expected.Pools = maps.Clone(c.Before.Pools)
	sizes := map[string]int64{}
	for id, target := range c.Targets {
		pool := expected.Pools[id]
		if pool.Held < target {
			sizes[id] = pool.Held
			pool.Desired = pool.Held
			expected.Pools[id] = pool
		}
	}
	return expected, sizes
}

func (c groupGrowthReceipt) configKeepsRecordedPools(want map[string]int64) bool {
	for id := range c.Targets {
		if size, configured := want[id]; !configured || size != c.Before.Pools[id].Held {
			return false
		}
	}
	return true
}

func (c groupGrowthReceipt) acceptsHeld(want map[string]int64) bool {
	if c.Stage != scaleSettledShort && c.Stage != scaleCorrectionRequested && c.Stage != scaleCorrected {
		return false
	}
	if !c.configKeepsRecordedPools(want) {
		return false
	}
	for id, size := range want {
		if pool, exists := c.Before.Pools[id]; !exists || !pool.Observed || pool.Held != size {
			return false
		}
	}
	return true
}

// A plan that accepts the recorded pools' held counts can grow siblings
// after the recorded shortfalls have been corrected.
func (c groupGrowthReceipt) siblingGrowth(want, growing map[string]int64) map[string]int64 {
	if (c.Stage != scaleSettledShort && c.Stage != scaleCorrectionRequested && c.Stage != scaleCorrected) ||
		!c.configKeepsRecordedPools(want) {
		return nil
	}
	var siblings map[string]int64
	for id, size := range growing {
		if _, recorded := c.Targets[id]; recorded {
			// A saved plan can still show growth from a stale Terraform count.
			continue
		}
		pool := c.Before.Pools[id]
		if !pool.Observed || pool.Desired != pool.Held || size <= pool.Held {
			return nil
		}
		if siblings == nil {
			siblings = make(map[string]int64)
		}
		siblings[id] = size
	}
	return siblings
}

func addGroupGrowthRefusal(diags *diag.Diagnostics, err error) {
	if errors.Is(err, errGroupGrowthResendRefused) {
		addAdvisedError(diags, "Could not verify the instance group growth after the resend",
			"Plan again with refresh on before applying.", err)
		return
	}
	addAdvisedError(diags, "Could not verify instance group growth recovery",
		"For POOL_COUNT_MISMATCH without verified ownership, confirm the platform operation and held count. "+
			"If a manual count correction is needed, run `terraform apply -refresh-only` after the correction.", err)
}

func saveGroupGrowth(ctx context.Context, private privateWriter, receipt groupGrowthReceipt) diag.Diagnostics {
	ctx = context.WithoutCancel(ctx)
	if receipt.Stage == "" {
		return groupGrowthKey.clear(ctx, private)
	}
	return groupGrowthKey.set(ctx, private, receipt)
}

func storeGroupGrowth(ctx context.Context, private privateWriter, receipt groupGrowthReceipt) error {
	if diags := saveGroupGrowth(ctx, private, receipt); diags.HasError() {
		return errors.New(diags.Errors()[0].Detail())
	}
	return nil
}

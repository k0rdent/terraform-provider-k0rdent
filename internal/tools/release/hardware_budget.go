package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

var errHardwareScaleMinimum = errors.New("scaling up from zero needs minimum 0")

func hardwareBudgetCap(raw string) (int64, error) {
	if raw == "" {
		return math.MaxInt64, nil
	}
	ceiling, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || ceiling < 0 {
		return 0, fmt.Errorf("%s must be a nonnegative integer", hardwareNodeBudget)
	}
	return ceiling, nil
}

func (d *hardwareReleaseDriver) checkStepCapacity(ctx context.Context, step releaseStep) error {
	capacity, capacityErr := checkHardwareCapacity(ctx, d.do)
	if capacityErr != nil && (!errors.Is(capacityErr, errHardwareCapacityInsufficient) || capacity.Budget < hardwareNodeFloor) {
		return capacityErr
	}
	if err := d.checkWalkthroughCapacity(ctx, step.Step, capacity); err != nil {
		return err
	}
	if capacityErr != nil {
		return capacityErr
	}
	if capacity.QuotaHeadroom == nil {
		fmt.Fprintf(d.report, "Project sets no node quota. Release budget: %d nodes from %s. Checked %d capacity pool(s).\n",
			capacity.Budget, hardwareNodeBudget, len(capacity.Pools))
	} else {
		fmt.Fprintf(d.report, "Project quota headroom: %d nodes. Release budget: %d nodes. Checked %d capacity pool(s).\n",
			*capacity.QuotaHeadroom, capacity.Budget, len(capacity.Pools))
	}
	return nil
}

func (d *hardwareReleaseDriver) checkWalkthroughCapacity(ctx context.Context, step string, capacity hardwareCapacity) error {
	switch step {
	case stepPreflight, stepRest:
		pools, err := hardwareClusterPools(ctx, d.do, d.do["REAL_API_CLUSTER_TYPE"])
		if err != nil {
			return err
		}
		layout := realapi.PlanPoolWalkthrough(pools, true, true, capacity.Budget)
		if layout.Skip != "" {
			fmt.Fprintln(d.report, "Pool metadata checks skipped:", layout.Skip)
		} else if layout.GrowSkip != "" {
			fmt.Fprintln(d.report, "Pool metadata growth skipped:", layout.GrowSkip)
		}
		return capacity.checkPeak(stepRest, layout.Peak())
	default:
		peak, err := hardwareStepNodes(ctx, d.do, step)
		if err != nil {
			return err
		}
		return capacity.checkPeak(step, peak)
	}
}

func (c hardwareCapacity) checkPeak(step string, peak int64) error {
	if peak > c.Budget {
		return fmt.Errorf("%w: %s can need %d nodes, above the %d-node release budget",
			errHardwareCapacityInsufficient, step, peak, c.Budget)
	}
	required := int64(0)
	for _, pool := range c.Pools {
		required += pool.Required
		if required >= peak {
			return nil
		}
	}
	return fmt.Errorf("%w: REAL_API_CAPACITY_POOLS require %d nodes; %s needs %d",
		errHardwareCapacityInsufficient, required, step, peak)
}

func hardwareStorageType(e env) string {
	return cmp.Or(e["TF_VAR_cluster_type_id"], e["REAL_API_CLUSTER_TYPE"])
}

func hardwareStepNodes(ctx context.Context, e env, step string) (int64, error) {
	id := e["ACC_REAL_CLUSTER_TYPE"]
	switch step {
	case stepUpgrade:
		id = e["REAL_API_CLUSTER_TYPE"]
	case stepStorage:
		id = hardwareStorageType(e)
	}
	pools, err := hardwareClusterPools(ctx, e, id)
	if err != nil {
		return 0, err
	}
	switch step {
	case stepUpgrade:
		return hardwareUpgradeNodes(pools)
	case stepSmoke:
		return hardwareClusterNodes(pools, map[string]int64{e["ACC_REAL_WORKER_POOL"]: 1})
	case stepStorage:
		return hardwareStorageNodes(pools, e["LIVE_WORKERS"])
	case stepPipelineScale:
		return hardwareScaleNodes(pools, e)
	default:
		return hardwarePipelineNodes(pools, e, step)
	}
}

func hardwareClusterPools(ctx context.Context, e env, id string) ([]k0rdent.ClusterTypeNodePool, error) {
	if !hardwareQuotaID.MatchString(id) {
		return nil, errors.New("set the hardware step's cluster type to a cluster type ID")
	}
	api, err := hardwareCapacityAPI(e)
	if err != nil {
		return nil, errors.New("the hardware step needs a valid API endpoint")
	}
	result, err := api.GetClusterTypeWithResponse(ctx, e["K0RDENT_REGION"], id, nil)
	if err != nil || result.JSON200 == nil || result.JSON200.Status != k0rdent.ClusterTypeVersionStatusAvailable {
		return nil, fmt.Errorf("could not read available hardware cluster type %s", id)
	}
	return result.JSON200.NodePools, nil
}

func hardwareClusterNodes(pools []k0rdent.ClusterTypeNodePool, counts map[string]int64) (int64, error) {
	var total int64
	matched := 0
	for _, pool := range pools {
		if n, ok := counts[pool.Id]; ok {
			total += n
			matched++
		} else if pool.NodeCountDefault != nil {
			total += int64(*pool.NodeCountDefault)
		} else {
			return 0, fmt.Errorf("the hardware step needs a default size for pool %s", pool.Id)
		}
	}
	if matched != len(counts) {
		return 0, errors.New("a requested hardware step pool is missing from the cluster type")
	}
	return total, nil
}

func hardwareFirstWorker(pools []k0rdent.ClusterTypeNodePool) (k0rdent.ClusterTypeNodePool, error) {
	i := slices.IndexFunc(pools, func(pool k0rdent.ClusterTypeNodePool) bool {
		return pool.Role == k0rdent.NodePoolRoleWorker
	})
	if i < 0 {
		return k0rdent.ClusterTypeNodePool{}, errors.New("the hardware step needs a worker pool")
	}
	return pools[i], nil
}

func hardwareUpgradeNodes(pools []k0rdent.ClusterTypeNodePool) (int64, error) {
	walkthrough, err := hardwareWalkthroughNodes(pools)
	if err != nil {
		return 0, err
	}
	worker, err := hardwareFirstWorker(pools)
	if err != nil {
		return 0, err
	}
	// The previous release's cluster walkthrough also tries one worker above the minimum.
	grown, err := hardwareClusterNodes(pools, map[string]int64{worker.Id: int64(*cmp.Or(worker.NodeCountMin, new(int32))) + 1})
	return max(walkthrough, grown), err
}

func hardwareStorageNodes(pools []k0rdent.ClusterTypeNodePool, raw string) (int64, error) {
	worker, err := hardwareFirstWorker(pools)
	if err != nil {
		return 0, err
	}
	workers, err := strconv.ParseInt(cmp.Or(raw, "1"), 10, 32)
	if err != nil || workers < 1 {
		return 0, errors.New("LIVE_WORKERS must be a positive node count")
	}
	return hardwareClusterNodes(pools, map[string]int64{worker.Id: workers})
}

func hardwareScaleNodes(pools []k0rdent.ClusterTypeNodePool, e env) (int64, error) {
	worker := e["ACC_REAL_WORKER_POOL"]
	poolIndex := slices.IndexFunc(pools, func(pool k0rdent.ClusterTypeNodePool) bool {
		return pool.Id == worker && pool.Role == k0rdent.NodePoolRoleWorker
	})
	if poolIndex < 0 {
		return 0, fmt.Errorf("ACC_REAL_WORKER_POOL names %q, which is not a worker pool in the cluster type", worker)
	}
	if minimum := pools[poolIndex].NodeCountMin; minimum != nil && *minimum > 0 {
		return 0, fmt.Errorf("the cluster type's worker pool %s has minimum %d. %w", worker, *minimum, errHardwareScaleMinimum)
	}
	counts := map[string]int64{worker: 2}
	if base := e["ACC_REAL_PIPELINE_SCALE_BASE_POOL"]; base != "" {
		if base == worker {
			return 0, errors.New("ACC_REAL_PIPELINE_SCALE_BASE_POOL must differ from ACC_REAL_WORKER_POOL")
		}
		counts[base] = 1
	}
	return hardwareClusterNodes(pools, counts)
}

func hardwarePipelineNodes(pools []k0rdent.ClusterTypeNodePool, e env, step string) (int64, error) {
	worker := e["ACC_REAL_WORKER_POOL"]
	counts, err := hardwarePipelineCounts(e["ACC_REAL_PIPELINE_NODE_POOL"], worker)
	if err != nil {
		return 0, err
	}
	peak, err := hardwareClusterNodes(pools, counts)
	if err != nil || step == stepPipelineCore {
		return peak, err
	}
	if step == stepPipelineRecovery || step == stepPipeline {
		// KilledUpdate uses one control-plane node and scales to two workers.
		grown, err := hardwareInterruptedNodes(pools, worker, 2)
		if err != nil {
			return 0, err
		}
		peak = max(peak, grown)
	}
	if step == stepPipelineTokens || step == stepPipeline {
		// TakenIDSecondState needs quota for a duplicate request beside its owner.
		owner, err := hardwareInterruptedNodes(pools, worker, 0)
		if err != nil {
			return 0, err
		}
		peak = max(peak, owner*2)
	}
	if step == stepPipeline {
		scaled, err := hardwareScaleNodes(pools, e)
		return max(peak, scaled), err
	}
	return peak, nil
}

func hardwarePipelineCounts(raw, worker string) (map[string]int64, error) {
	if raw == "" {
		return map[string]int64{worker: 0}, nil
	}
	var configured map[string]struct {
		Count *int32 `json:"node_count"`
	}
	if err := json.Unmarshal([]byte(raw), &configured); err != nil || len(configured) == 0 {
		return nil, errors.New("ACC_REAL_PIPELINE_NODE_POOL must be a nonempty JSON object of pool node counts")
	}
	counts := make(map[string]int64, len(configured))
	for id, pool := range configured {
		if pool.Count == nil || *pool.Count < 0 {
			return nil, errors.New("ACC_REAL_PIPELINE_NODE_POOL needs a nonnegative node_count for each pool")
		}
		counts[id] = int64(*pool.Count)
	}
	return counts, nil
}

func hardwareInterruptedNodes(pools []k0rdent.ClusterTypeNodePool, worker string, workers int64) (int64, error) {
	counts := map[string]int64{worker: workers}
	for _, pool := range pools {
		if pool.Role == k0rdent.NodePoolRoleControlPlane {
			counts[pool.Id] = 1
		}
	}
	return hardwareClusterNodes(pools, counts)
}

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"path"
	"slices"
	"strconv"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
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

// mostServers is what a release run may ever hold, whatever the quota or a
// shared pool has room for.
const mostServers = poolcapacity.MaxReleaseServers

// requireServerCap checks that the release run has an explicit server cap
// within the allowed range. The runner checks the platform quota separately.
func requireServerCap(raw string) error {
	ceiling, err := hardwareBudgetCap(raw)
	if err != nil {
		return err
	}
	if raw == "" || ceiling < hardwareNodeFloor || ceiling > mostServers {
		return fmt.Errorf("set %s to %d. The release run holds no more servers than that, and got %q", hardwareNodeBudget, mostServers, raw)
	}
	return nil
}

// stepNodes is what a step outside the pipeline suite holds at its peak.
func (d *hardwareReleaseDriver) stepNodes(ctx context.Context, step string, machines machineCounts) (int64, error) {
	if step != stepPreflight && step != stepRest {
		return d.otherNodes(ctx, step, machines)
	}
	capacity, err := d.readCapacity(ctx)
	live := capacity
	d.measured, d.shortage = &live, err
	if step == stepRest {
		// A deleted cluster can still count against the quota. This step only
		// needs to know what it may use, and waits for it before it starts.
		if capacity, err = declaredCapacity(capacity, err); err != nil {
			return 0, err
		}
	}
	if err != nil && (!errors.Is(err, errHardwareCapacityInsufficient) || capacity.Budget < hardwareNodeFloor) {
		return 0, err
	}
	pools, err := d.clusterPools(ctx, d.do["REAL_API_CLUSTER_TYPE"])
	if err != nil {
		return 0, err
	}
	layout := realapi.PlanPoolWalkthrough(pools, true, true, capacity.Budget)
	if layout.Grown == 0 {
		need := realapi.PlanPoolWalkthrough(pools, true, true, math.MaxInt64)
		if need.Grow > capacity.Budget {
			return 0, capacity.checkPeak("rest worker growth", need.Grow)
		}
		return 0, fmt.Errorf("rest requires worker growth: %s", cmp.Or(layout.Skip, layout.GrowSkip))
	}
	if layout.Control == "" {
		return 0, errors.New("rest worker growth needs a control-plane pool that can run one node within its default size")
	}
	maps.Copy(machines, layout.MachineNeeds(pools))
	return layout.Peak(), nil
}

// declaredCapacity has the servers the run declared as its budget, whatever the
// quota has room for right now.
func declaredCapacity(c hardwareCapacity, err error) (hardwareCapacity, error) {
	if err != nil && !errors.Is(err, errHardwareCapacityInsufficient) || len(c.Pools) == 0 {
		return c, err
	}
	c.Budget = c.limit()
	return c, nil
}

// limit is how many nodes the run may hold at once: the quota's limit, and no more
// than the declared pools, whose free servers were checked.
func (c hardwareCapacity) limit() int64 {
	var declared int64
	for _, pool := range c.Pools {
		declared += pool.Required
	}
	return min(c.Budget, declared)
}

// machineCounts keeps the cluster type's machine requirements separate from
// the node quota. Several node pools can use the same machine type.
type machineCounts map[string]int64

func (m machineCounts) add(pool k0rdent.ClusterTypeNodePool, count int64) {
	if m != nil && count != 0 {
		m[path.Base(pool.MachineType)] += count
	}
}

func (m machineCounts) fits(need machineCounts) bool {
	for kind, count := range need {
		if m[kind] < count {
			return false
		}
	}
	return true
}

func (m machineCounts) reserve(need machineCounts) {
	for kind, count := range need {
		m[kind] -= count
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

// stepClusterType is the cluster type that a step creates its clusters from.
func stepClusterType(e env, step string) string {
	switch {
	case step == stepSmoke || len(hardwareStepTests(step)) != 0:
		return e["ACC_REAL_CLUSTER_TYPE"]
	case step == stepStorage:
		return hardwareStorageType(e)
	default:
		return e["REAL_API_CLUSTER_TYPE"]
	}
}

func hardwareStepNodes(ctx context.Context, e env, step string) (int64, error) {
	return (&hardwareReleaseDriver{do: e}).otherNodes(ctx, step, nil)
}
func (d *hardwareReleaseDriver) otherNodes(ctx context.Context, step string, machines machineCounts) (int64, error) {
	e := d.do
	if step == stepNetworks {
		return 0, nil
	}
	pools, err := d.clusterPools(ctx, stepClusterType(e, step))
	if err != nil {
		return 0, err
	}
	switch upgradeStage(step) {
	case stepUpgrade:
		return hardwareUpgradeNodes(pools, machines)
	case stepUpgradeWalkthroughs:
		return hardwareWalkthroughNodes(pools)
	case stepSmoke:
		return hardwareClusterNodes(pools, map[string]int64{e["ACC_REAL_WORKER_POOL"]: 1}, machines)
	case stepStorage:
		return hardwareStorageNodes(pools, e["LIVE_WORKERS"], machines)
	default:
		return 0, fmt.Errorf("no node count for the hardware step %s", step)
	}
}

// upgradePhases returns the initial and peak server counts for the upgrade
// step. The peak includes the worker added in the first step or the full
// example's hosts.
func (d *hardwareReleaseDriver) upgradePhases(ctx context.Context, step string, machines, growth machineCounts) (start, peak int64, err error) {
	pools, err := d.clusterPools(ctx, d.do["REAL_API_CLUSTER_TYPE"])
	if err != nil {
		return 0, 0, err
	}
	if step == stepUpgradeWalkthroughs {
		own, hosts, partsErr := hardwareWalkthroughParts(pools, machines, growth)
		return own, own + hosts, partsErr
	}
	if start, err = hardwareUpgradeNodes(pools, machines); err != nil {
		return 0, 0, err
	}
	worker, err := hardwareFirstWorker(pools)
	if err != nil {
		return 0, 0, err
	}
	growth.add(worker, 1)
	return start, start + 1, nil
}

func (d *hardwareReleaseDriver) clusterPools(ctx context.Context, id string) ([]k0rdent.ClusterTypeNodePool, error) {
	if !hardwareQuotaID.MatchString(id) {
		return nil, errors.New("set the hardware step's cluster type to a cluster type ID")
	}
	if pools, ok := d.catalog[id]; ok {
		return pools, nil
	}
	api, err := d.client()
	if err != nil {
		return nil, errors.New("the hardware step needs a valid API endpoint")
	}
	result, err := api.GetClusterTypeWithResponse(ctx, d.do["K0RDENT_REGION"], id, nil)
	if err != nil || result.JSON200 == nil || result.JSON200.Status != k0rdent.ClusterTypeVersionStatusAvailable {
		return nil, fmt.Errorf("could not read available hardware cluster type %s", id)
	}
	if d.catalog == nil {
		d.catalog = make(map[string][]k0rdent.ClusterTypeNodePool)
	}
	d.catalog[id] = result.JSON200.NodePools
	return result.JSON200.NodePools, nil
}

func hardwareClusterNodes(pools []k0rdent.ClusterTypeNodePool, counts map[string]int64, machines machineCounts) (int64, error) {
	var total int64
	matched := 0
	for _, pool := range pools {
		if n, ok := counts[pool.Id]; ok {
			total += n
			machines.add(pool, n)
			matched++
		} else if pool.NodeCountDefault != nil {
			total += int64(*pool.NodeCountDefault)
			machines.add(pool, int64(*pool.NodeCountDefault))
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

// hardwareUpgradeNodes is the previous release's cluster walkthrough, which asks
// for the worker pool's minimum.
func hardwareUpgradeNodes(pools []k0rdent.ClusterTypeNodePool, machines machineCounts) (int64, error) {
	worker, err := hardwareFirstWorker(pools)
	if err != nil {
		return 0, err
	}
	return hardwareClusterNodes(pools, map[string]int64{worker.Id: int64(*cmp.Or(worker.NodeCountMin, new(int32)))}, machines)
}

func hardwareStorageNodes(pools []k0rdent.ClusterTypeNodePool, raw string, machines machineCounts) (int64, error) {
	worker, err := hardwareFirstWorker(pools)
	if err != nil {
		return 0, err
	}
	workers, err := strconv.ParseInt(cmp.Or(raw, "1"), 10, 32)
	if err != nil || workers < 1 {
		return 0, errors.New("LIVE_WORKERS must be a positive node count")
	}
	return hardwareClusterNodes(pools, map[string]int64{worker.Id: workers}, machines)
}

func hardwareScaleNodes(pools []k0rdent.ClusterTypeNodePool, e env, machines machineCounts) (int64, error) {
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
	counts := map[string]int64{worker: 1}
	if base := e["ACC_REAL_PIPELINE_SCALE_BASE_POOL"]; base != "" {
		if base == worker {
			return 0, errors.New("ACC_REAL_PIPELINE_SCALE_BASE_POOL must differ from ACC_REAL_WORKER_POOL")
		}
		counts[base] = 1
	}
	return hardwarePinnedNodes(pools, counts, machines)
}

// growingPoolNodes adds a server where the API can't grow an empty pool. The
// test then grows one that has a server already.
func growingPoolNodes(ctx context.Context, nodes int64) (int64, error) {
	version, _, err := realapi.LandscapeAPIVersion(ctx)
	if err == nil && provider.EmptyPoolScaleAffected(version) {
		nodes++
	}
	return nodes, err
}

// hardwareTestNodes is a pipeline test's peak. Most hold one cluster at the
// configured pool counts.
func hardwareTestNodes(pools []k0rdent.ClusterTypeNodePool, e env, test string) (int64, error) {
	return pipelineMachines(pools, e, test, nil)
}

func pipelineMachines(pools []k0rdent.ClusterTypeNodePool, e env, test string, machines machineCounts) (int64, error) {
	worker := e["ACC_REAL_WORKER_POOL"]
	switch test {
	case pipelineTestPrefix + "SkipDestroyWhenNoClusterExists":
		return 0, nil
	case testmatrix.PipelineKilledScaleTest, testmatrix.PipelineScaleFromZeroTest, testmatrix.PipelineNewClusterTest:
		return hardwareScaleNodes(pools, e, machines)
	case testmatrix.PipelineDroppedDeleteTest, testmatrix.PipelineEarlyDeleteTest:
		return hardwarePinnedNodes(pools, map[string]int64{worker: 0}, machines)
	}
	counts, err := hardwarePipelineCounts(e["ACC_REAL_PIPELINE_NODE_POOL"], worker)
	if err != nil {
		return 0, err
	}
	nodes, err := hardwareClusterNodes(pools, counts, machines)
	if err != nil || test != testmatrix.PipelineSharedClusterTest {
		return nodes, err
	}
	// The duplicate ID test needs quota for the smallest cluster in addition to the
	// shared cluster.
	refused, err := hardwarePinnedNodes(pools, map[string]int64{worker: 0}, machines)
	return nodes + refused, err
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

// hardwarePinnedNodes is a cluster whose test asks for one control-plane node,
// whatever the cluster type's default is.
func hardwarePinnedNodes(pools []k0rdent.ClusterTypeNodePool, counts map[string]int64, machines machineCounts) (int64, error) {
	for _, pool := range pools {
		if pool.Role == k0rdent.NodePoolRoleControlPlane {
			counts[pool.Id] = 1
		}
	}
	return hardwareClusterNodes(pools, counts, machines)
}

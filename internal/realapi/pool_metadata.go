package realapi

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

const walkthroughPoolKey = "walkthrough.example.com/pool"

// updatedWorkerPool is the pool label value the walkthrough applies to the
// worker pool in place, and the role a Node takes once it carries it.
const updatedWorkerPool = "worker-updated"

type walkthroughPool struct {
	Count int
	Value string
	// Startup adds startupTaint to the pool.
	Startup bool
	Labels  map[string]string  `json:"labels"`
	Taints  []walkthroughTaint `json:"taints"`
}

type walkthroughTaint struct {
	Key    string `json:"key"`
	Value  string `json:"value,omitempty"`
	Effect string `json:"effect"`
}

func walkthroughPoolTaint(value string) walkthroughTaint {
	return walkthroughTaint{Key: walkthroughPoolKey, Value: value, Effect: "PreferNoSchedule"}
}

//go:embed pool_override.tf
var poolOverlay []byte

//go:embed pool_check.tf
var poolConfig []byte

func metadataOnly(f walkthrough.Tfvars) walkthrough.Tfvars {
	f.Settings, f.Build = maps.Clone(f.Settings), maps.Clone(f.Build)
	if f.Build == nil {
		f.Build = map[string]bool{}
	}
	f.Build["instance_group"], f.Build["vpc_peering"], f.Build["file_store"] = false, false, false
	return f
}

type poolCheck struct {
	PoolWalkthroughLayout
	counts map[string]int
	labels map[string]string
	// startup is the pool that carries startupTaint, if any.
	startup string
}

func newPoolCheck(f walkthrough.Tfvars, l PoolWalkthroughLayout) poolCheck {
	counts := l.initialCounts()
	labels := map[string]string{l.Primary: "worker"}
	if l.Secondary != "" {
		labels[l.Secondary] = "system"
	}
	f.Settings["pool_check_counts"], f.Settings["pool_check_labels"] = counts, labels
	return poolCheck{PoolWalkthroughLayout: l, counts: counts, labels: labels}
}

func (w walkthroughRun) checkPoolMetadata(ctx context.Context, dir string, f walkthrough.Tfvars, l poolCheck) error {
	pools, err := w.poolTargets(dir, l)
	if err != nil {
		w.runner.failStep(fullEverything+"-pool-targets", err)
		return err
	}
	var nodes *walkthroughNodes
	if w.hardware() {
		nodes = &walkthroughNodes{dir: dir, runner: w.runner, pick: w.pick, fake: w.mode == hwFake}
	}
	if err := w.checkPools(ctx, dir, "create", pools, nodes); err != nil {
		return err
	}
	var cleared *clearedTaint
	if nodes != nil {
		cluster, readErr := readWalkthroughCluster(w.runner, dir, "")
		if readErr != nil {
			w.runner.failStep(ClearedTaintStep, readErr)
			return readErr
		}
		cleared = nodes.watchClearedTaint(cluster.ID)
		defer cleared.close()
		if clearErr := cleared.clear(ctx); clearErr != nil {
			w.runner.failStep(ClearedTaintStep, clearErr)
			return clearErr
		}
		cleared.keepWatching(ctx)
	}
	pools[l.Primary].Value = updatedWorkerPool
	l.labels[l.Primary] = pools[l.Primary].Value
	if err := w.applyPoolChange(ctx, dir, "update", f); err != nil {
		return err
	}
	if err := w.checkPools(ctx, dir, "update", pools, nodes); err != nil {
		return err
	}
	if cleared != nil {
		if err := cleared.finish(ctx); err != nil {
			return err
		}
	}
	if err := w.growMetadata(ctx, dir, f, l, pools, nodes); err != nil {
		return err
	}
	if nodes == nil {
		w.runner.o.note("the kind comparison checks platform pool metadata. The mock workload has no Nodes to inspect or taint.")
		return nil
	}
	return w.checkNodeLocalTaint(ctx, dir, l.Primary, pools[l.Primary], nodes)
}

func (w walkthroughRun) growMetadata(ctx context.Context, dir string, f walkthrough.Tfvars, l poolCheck, pools map[string]*walkthroughPool, nodes *walkthroughNodes) error {
	if l.Grown == 0 {
		return nil // preflight records why growth is unavailable
	}
	counts := l.counts
	if l.Secondary != "" && l.SecondMinimum < l.Second {
		counts[l.Secondary] = l.SecondMinimum
		if err := w.applyPoolChange(ctx, dir, "drain-system", f); err != nil {
			return err
		}
		pools[l.Secondary].Count = l.SecondMinimum
	}
	if l.FromZero {
		// The check after it waits until the old Node is gone, so the one that
		// comes with the growth is new.
		counts[l.Primary], pools[l.Primary].Count = 0, 0
		if err := w.applyPoolChange(ctx, dir, "empty", f); err != nil {
			return err
		}
		if err := w.checkPools(ctx, dir, "empty", pools, nodes); err != nil {
			return err
		}
	}
	if err := w.awaitServers(ctx, growServers, int64(l.Grown-l.grownFrom())); err != nil {
		return err
	}
	counts[l.Primary], pools[l.Primary].Count = l.Grown, l.Grown
	if err := w.applyPoolChange(ctx, dir, "grow", f); err != nil {
		return err
	}
	if err := w.checkPools(ctx, dir, "grow", pools, nodes); err != nil {
		return err
	}
	if w.mode == hwReal && l.Control != "" && l.Initial > 0 && l.Grown > l.grownFrom() {
		w.runner.passPoolStep(fullEverything+"-pool-grow-worker", fmt.Sprintf("worker %s grew from %d to %d with %s at one", l.Primary, l.grownFrom(), l.Grown, l.Control))
	}
	return nil
}

func (w walkthroughRun) applyPoolChange(ctx context.Context, dir, phase string, f walkthrough.Tfvars) error {
	step := fullEverything + "-pool-" + phase
	if err := w.fillFromShipped(dir, f); err != nil {
		w.runner.failStep(step+"-tfvars", err)
		return err
	}
	return w.applyAndReplan(ctx, step, dir)
}

// fillFromShipped starts from the shipped file, so new values replace the last
// ones instead of appending duplicate tfvars assignments.
func (w walkthroughRun) fillFromShipped(dir string, f walkthrough.Tfvars) error {
	shipped, err := readTreeFile(filepath.Join(w.examples, "full"), "terraform.tfvars")
	if err != nil {
		return err
	}
	filled, err := f.Into(fullEverything, string(shipped))
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "terraform.tfvars"), []byte(filled), 0o600)
}

func (w walkthroughRun) poolTargets(dir string, check poolCheck) (map[string]*walkthroughPool, error) {
	raw, err := w.runner.output(dir, tfAction{operation: tfOutput, format: tfJSON, name: "pool_check_defaults"})
	if err != nil {
		return nil, err
	}
	var pools map[string]*walkthroughPool
	if err := json.Unmarshal(raw, &pools); err != nil {
		return nil, err
	}
	for id, value := range check.labels {
		pool := pools[id]
		if pool == nil {
			return nil, fail("pool %s: ClusterType defaults missing from walkthrough output", id)
		}
		pool.Value = value
		pool.Count = check.counts[id]
		pool.Startup = id == check.startup
	}
	return pools, nil
}

func (w walkthroughRun) checkPools(ctx context.Context, dir, phase string, pools map[string]*walkthroughPool, nodes *walkthroughNodes) error {
	step := fullEverything + "-pool-" + phase
	id, detail, err := w.poolState(dir, pools)
	if err != nil {
		w.runner.failStep(step+"-state", err)
		return err
	}
	w.runner.passPoolStep(step+"-state", detail)
	if nodes == nil {
		return nil
	}
	if err := nodes.check(ctx, id, phase, pools); err != nil {
		w.runner.failStep(step+"-nodes", err)
		return err
	}
	return w.recordPoolNodes(step+"-nodes", phase, nodes)
}

// poolState compares the cluster's pools in state with what was asked for,
// and returns the cluster's ID.
func (w walkthroughRun) poolState(dir string, pools map[string]*walkthroughPool) (id, detail string, err error) {
	cluster, err := readWalkthroughCluster(w.runner, dir, "")
	if err == nil {
		err = cluster.check(pools)
	}
	if w.mode == hwReal && err == nil {
		if control := w.hw.layout.Control; control != "" && cluster.Pools[control].Count != 1 {
			err = fail("control-plane pool %s must be configured with one node", control)
		}
	}
	return cluster.ID, fmt.Sprintf("labels and effective_taints verified for %v", slices.Sorted(maps.Keys(pools))), err
}

const poolUpdateUnobserved = "no existing worker Node was observed with both the updated label and taint"

func (w walkthroughRun) recordPoolNodes(step, phase string, nodes *walkthroughNodes) error {
	r := w.runner
	if phase == "update" && !nodes.updated {
		err := fail("%s", poolUpdateUnobserved)
		r.failStep(step, err)
		if w.mode == hwReal {
			w.hw.poolUpdateFailure = poolUpdateUnobserved
		}
		return err
	}
	r.passPoolStep(step, nodes.summary())
	return nil
}

func (r *tfRun) passPoolStep(step, detail string) {
	appendLine(filepath.Join(r.dir, "steps"), step+" 0")
	appendLine(filepath.Join(r.dir, step+".log"), detail)
	r.result("PASS", filepath.Base(r.dir)+"/"+step, detail)
	r.o.good("%s/%s: %s", filepath.Base(r.dir), step, detail)
}

// platformStep records a step that ran to its end without a verdict on the
// provider.
func (r *tfRun) platformStep(step, detail string) {
	appendLine(filepath.Join(r.dir, "steps"), step+" 0")
	appendLine(filepath.Join(r.dir, step+".log"), detail)
	r.result(PlatformResult, filepath.Base(r.dir)+"/"+step, detail)
	r.o.warn("%s/%s: %s", filepath.Base(r.dir), step, detail)
}

type walkthroughCluster struct {
	ID    string `json:"id"`
	Pools map[string]struct {
		Count  int                `json:"node_count"`
		Labels map[string]string  `json:"labels"`
		Taints []walkthroughTaint `json:"effective_taints"`
	} `json:"node_pool"`
}

func readWalkthroughCluster(r *tfRun, dir, plan string) (walkthroughCluster, error) {
	var cluster walkthroughCluster
	raw, err := r.output(dir, tfAction{operation: tfShow, file: plan})
	if err != nil {
		return cluster, err
	}
	var s struct {
		jsonState
		PlannedValues struct {
			RootModule jsonModule `json:"root_module"`
		} `json:"planned_values"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return cluster, err
	}
	if plan != "" {
		s.Values.RootModule = s.PlannedValues.RootModule
	}
	for _, res := range s.Values.RootModule.Resources {
		if res.Mode == "managed" && res.Type == resourceName("kubernetes_cluster") {
			raw, err := json.Marshal(res.Values)
			if err != nil {
				return cluster, err
			}
			err = json.Unmarshal(raw, &cluster)
			return cluster, err
		}
	}
	return cluster, fail("walkthrough cluster missing from Terraform state")
}

func (p walkthroughPool) taints() []walkthroughTaint {
	taints := append(slices.DeleteFunc(slices.Clone(p.Taints), func(t walkthroughTaint) bool {
		return t.Key == walkthroughPoolKey && t.Effect == "PreferNoSchedule"
	}), walkthroughPoolTaint(p.Value))
	if p.Startup {
		taints = append(taints, startupTaint)
	}
	return taints
}

func (c walkthroughCluster) check(pools map[string]*walkthroughPool) error {
	for _, id := range slices.Sorted(maps.Keys(pools)) {
		want, p := pools[id], c.Pools[id]
		labels := maps.Clone(want.Labels)
		if labels == nil {
			labels = map[string]string{}
		}
		labels[walkthroughPoolKey] = want.Value
		if p.Count != want.Count || !maps.Equal(p.Labels, labels) {
			return fail("pool %s: count %d and labels %v, want %d and %v", id, p.Count, p.Labels, want.Count, labels)
		}
		if !sameTaints(p.Taints, want.taints()) {
			return fail("pool %s: effective_taints %v, want %v", id, p.Taints, want.taints())
		}
	}
	return nil
}

func sameTaints(have, want []walkthroughTaint) bool {
	if len(have) != len(want) {
		return false
	}
	counts := map[walkthroughTaint]int{}
	for _, t := range want {
		counts[t]++
	}
	for _, t := range have {
		if counts[t] == 0 {
			return false
		}
		counts[t]--
	}
	return true
}

func (w walkthroughRun) runKindMetadata(ctx context.Context, dir string, f walkthrough.Tfvars) error {
	clusterType := fakePoolMetadataType
	if w.mode == kindReal {
		clusterType = os.Getenv(kindPoolMetadataTypeEnv)
	}
	layout, err := w.kindMetadataLayout(ctx, clusterType)
	if err != nil {
		w.runner.failStep(fullEverything+"-pool-targets", err)
		return err
	}
	f.Values["cluster_type"] = clusterType
	return w.runMetadata(ctx, fullEverything, dir, f, layout)
}

func (w walkthroughRun) kindMetadataLayout(ctx context.Context, clusterType string) (PoolWalkthroughLayout, error) {
	if clusterType == "" {
		return PoolWalkthroughLayout{}, fail("%s comes from the reservation-backed fixture that make real-api-check provisions", kindPoolMetadataTypeEnv)
	}
	api, err := walkthroughClient(w.runner.env)
	if err != nil {
		return PoolWalkthroughLayout{}, err
	}
	ct, err := api.GetClusterTypeWithResponse(ctx, w.pick.Region, clusterType, nil)
	if err != nil || ct.JSON200 == nil {
		return PoolWalkthroughLayout{}, fail("could not read the kind fixture's pool layout for %s", clusterType)
	}
	layout := PlanPoolWalkthrough(ct.JSON200.NodePools, true, false, math.MaxInt64)
	if layout.Secondary == "" || layout.Grown == 0 {
		return PoolWalkthroughLayout{}, fail("kind fixture %s needs reservations for two worker pools and one growth node", clusterType)
	}
	return layout, nil
}

const hardwareMetadataDir = "pool-metadata"
const singleWorkerMetadataType = "walkthrough-one-worker"
const controlPlaneOnlyType = "walkthrough-control-plane-only"

func hardwareFakeType(l PoolWalkthroughLayout) string {
	if l.Secondary != "" {
		return fakePoolMetadataType
	}
	return singleWorkerMetadataType
}

func (w walkthroughRun) runHardwareMetadata(ctx context.Context) error {
	if w.hw.layout.Skip != "" || w.keep {
		if w.keep && w.hw.layout.Skip == "" {
			w.runner.result("SKIP", "pool metadata", "REAL_API_KEEP retains the baseline resources and their capacity")
		}
		return nil
	}
	// The full example's servers aren't free the moment its destroy ends.
	if err := w.awaitServers(ctx, workerServers, w.hw.layout.Create); err != nil {
		return err
	}
	dir := filepath.Join(w.runner.dir, hardwareMetadataDir)
	if err := os.CopyFS(dir, os.DirFS(filepath.Join(w.examples, "full"))); err != nil {
		return err
	}
	w.prefix += "-pool"
	f, layout := w.hardwarePoolConfig()
	if err := w.pinClusterType(ctx, &f); err != nil {
		return err
	}
	if w.mode == hwReal {
		if err := RecordWalkthroughNames(sweepListFromEnv(os.Getenv), fullEverything, metadataOnly(f)); err != nil {
			return err
		}
	}
	return w.runMetadata(ctx, hardwareMetadataDir, dir, metadataOnly(f), layout)
}

// hardwarePoolConfig records the full example's inputs and cluster pools for
// this run. The fake catalog can define different pools.
func (w walkthroughRun) hardwarePoolConfig() (walkthrough.Tfvars, PoolWalkthroughLayout) {
	f := walkthrough.Reader(fullEverything, w.prefix, w.key, w.pick)
	w.hw.switches(&f, w.mode)
	layout := w.hw.layout
	if w.mode == hwFake {
		f.Values["cluster_type"] = hardwareFakeType(layout)
		layout.Control = "" // the comparison catalog has its own pools
		layout.Primary = "gpu-workers"
		if layout.Secondary != "" {
			layout.Secondary = "system-workers"
		}
	}
	return f, layout
}

func writePoolConfig(dir string) error {
	if err := os.WriteFile(filepath.Join(dir, "pool_check.tf"), poolConfig, 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "pool_override.tf"), poolOverlay, 0o600)
}

func (w walkthroughRun) runMetadata(ctx context.Context, name, dir string, f walkthrough.Tfvars, layout PoolWalkthroughLayout) error {
	check := newPoolCheck(f, layout)
	if err := writePoolConfig(dir); err != nil {
		return err
	}
	if w.hardware() {
		check.startup = check.Primary
		f.Settings[startupPoolSetting] = check.startup
		if err := raiseTimeouts(dir, getenv("OPERATION_TIMEOUT")); err != nil {
			return err
		}
	}
	var pair hardwareVersionPair
	if w.hardware() {
		pair = w.pinUpgradeSource(ctx, &f, check)
	}
	if err := f.Fill(fullEverything, dir); err != nil {
		w.runner.failStep(name+"-tfvars", err)
		return err
	}
	w.build = f.Build
	err := w.applyAndReplan(ctx, name, dir)
	if err == nil {
		err = w.checkPoolMetadata(ctx, dir, f, check)
	}
	if err == nil && w.hardware() {
		err = w.proveVersionUpgrade(ctx, dir, f, pair)
	}
	return w.finishWalkthrough(ctx, name, dir, err)
}

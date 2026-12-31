package realapi

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

const (
	HardwareVersionUpgrade             = "REAL_API_CLUSTER_TYPE_UPGRADE"
	HardwareVersionUpgradeStep         = "pool-metadata-version-upgrade"
	HardwareVersionUpgradeCatalog      = HardwareVersionUpgradeStep + "-catalog"
	HardwareVersionUpgradeOmitted      = "only one available cluster type version"
	HardwareVersionUpgradeIncompatible = "no compatible adjacent available cluster type versions"

	clusterTypeVersionPath = "/versions/"
)

type hardwareVersionPair struct {
	from, to uuid.UUID
	skip     string
	err      error
}

func (w walkthroughRun) hardwareUpgradeVersions(ctx context.Context, api *k0rdent.ClientWithResponses, typ string, check poolCheck) hardwareVersionPair {
	region := w.pick.Region
	history, err := preflightJSON[k0rdent.ClusterTypeVersionPage](ctx, w.hw, func(ctx context.Context) (*http.Response, error) {
		status := k0rdent.ClusterTypeVersionStatusAvailable
		return api.ListClusterTypeVersions(ctx, region, typ, &k0rdent.ListClusterTypeVersionsParams{Status: &status})
	})
	if err != nil {
		return hardwareVersionPair{err: err}
	}
	versions := history.Versions
	slices.SortFunc(versions, func(a, b k0rdent.ClusterTypeVersion) int { return cmp.Compare(pointed(a.Version), pointed(b.Version)) })
	ids, err := checkUpgradeHistory(typ, versions)
	if err != nil {
		return hardwareVersionPair{err: err}
	}
	w.runner.passPoolStep(HardwareVersionUpgradeCatalog, typ+" available versions "+strings.Join(ids, " "))
	newest := versions[len(versions)-1]
	if len(versions) == 1 {
		return hardwareVersionPair{from: *newest.VersionId, skip: HardwareVersionUpgradeOmitted}
	}
	head, err := w.hw.upgradeVersionDetail(ctx, api, region, typ, newest)
	if err != nil {
		return hardwareVersionPair{err: err}
	}
	return w.chooseUpgradePair(ctx, api, typ, head, versions[:len(versions)-1], check)
}

func (w walkthroughRun) chooseUpgradePair(ctx context.Context, api *k0rdent.ClientWithResponses, typ string, head k0rdent.ClusterType, versions []k0rdent.ClusterTypeVersion, check poolCheck) hardwareVersionPair {
	target := head
	for _, version := range slices.Backward(versions) {
		source, err := w.hw.upgradeVersionDetail(ctx, api, w.pick.Region, typ, version)
		if err != nil {
			return hardwareVersionPair{err: err}
		}
		if upgradeFits(head, source, target, check) {
			return hardwareVersionPair{from: *source.VersionId, to: *target.VersionId}
		}
		target = source
	}
	return hardwareVersionPair{from: *head.VersionId, skip: HardwareVersionUpgradeIncompatible}
}

func checkUpgradeHistory(typ string, versions []k0rdent.ClusterTypeVersion) ([]string, error) {
	if len(versions) == 0 {
		return nil, fail("%s returned no available versions", typ)
	}
	var last int32
	seen := map[uuid.UUID]bool{}
	ids := make([]string, 0, len(versions))
	for _, row := range versions {
		id := pointed(row.VersionId)
		if pointed(row.Version) <= last || id == uuid.Nil || seen[id] || row.Status != k0rdent.ClusterTypeVersionStatusAvailable {
			return nil, fail("%s returned an invalid available version list", typ)
		}
		last, seen[id] = pointed(row.Version), true
		ids = append(ids, id.String())
	}
	return ids, nil
}

func (hw *hwRun) upgradeVersionDetail(ctx context.Context, api *k0rdent.ClientWithResponses, region, typ string, version k0rdent.ClusterTypeVersion) (k0rdent.ClusterType, error) {
	id := *version.VersionId
	detail, err := preflightJSON[k0rdent.ClusterType](ctx, hw, func(ctx context.Context) (*http.Response, error) {
		return api.GetClusterTypeVersion(ctx, region, typ, id)
	})
	if err != nil {
		return detail, err
	}
	if pointed(detail.VersionId) != id || detail.Status != version.Status || pointed(detail.Version) != *version.Version {
		return detail, fail("cluster type version %s differs between the list and the version detail", id)
	}
	return detail, nil
}

func (w walkthroughRun) versionUpgradeEnabled() bool {
	return os.Getenv(HardwareVersionUpgrade) == "1" && (w.mode == hwReal || w.hw.upgradeSelected)
}

func (w walkthroughRun) pinUpgradeSource(ctx context.Context, f *walkthrough.Tfvars, check poolCheck) hardwareVersionPair {
	if !w.versionUpgradeEnabled() {
		return hardwareVersionPair{}
	}
	api, err := walkthroughClient(w.runner.env)
	if err != nil {
		return hardwareVersionPair{err: err}
	}
	typ := field(f.Values, "cluster_type")
	pair := w.hardwareUpgradeVersions(ctx, api, typ, check)
	if w.mode == hwReal {
		w.hw.upgradeSelected = pair.to != uuid.Nil
	}
	if pair.from != uuid.Nil {
		f.Settings["cluster_type_version"] = pair.from.String()
	}
	return pair
}

func upgradeFits(head, source, target k0rdent.ClusterType, check poolCheck) bool {
	if head.K8s == nil || source.K8s == nil || target.K8s == nil {
		return false
	}
	base, old, next := sortedPools(head.NodePools), sortedPools(source.NodePools), sortedPools(target.NodePools)
	if len(base) != len(old) || len(old) != len(next) {
		return false
	}
	counts := upgradeConfiguredCounts(base, check.counts)
	if !maps.Equal(counts, upgradeConfiguredCounts(old, check.counts)) || !maps.Equal(counts, upgradeConfiguredCounts(next, check.counts)) {
		return false
	}
	for i, p := range base {
		if !sameUpgradePool(p, old[i]) || !sameUpgradePool(p, next[i]) {
			return false
		}
		initial, configured := counts[p.Id]
		if configured && !checkUpgradePoolCounts(old[i], next[i], initial, check.PoolWalkthroughLayout) ||
			!configured && !upgradeDefaultsFit(p, old[i], next[i]) {
			return false
		}
	}
	return true
}

// The full example sets the first worker and any later worker with a positive minimum.
func upgradeConfiguredCounts(pools []k0rdent.ClusterTypeNodePool, overrides map[string]int) map[string]int {
	counts := maps.Clone(overrides)
	first := true
	for _, p := range pools {
		if p.Role != k0rdent.NodePoolRoleWorker {
			continue
		}
		if _, set := counts[p.Id]; !set && (first || poolMinimum(p) > 0) {
			counts[p.Id] = poolMinimum(p)
		}
		first = false
	}
	return counts
}

func sameUpgradePool(p, q k0rdent.ClusterTypeNodePool) bool {
	return p.Id == q.Id && p.Role == q.Role && p.MachineType == q.MachineType
}

func upgradeDefaultsFit(base, source, target k0rdent.ClusterTypeNodePool) bool {
	// An omitted pool uses the source default at create and keeps that count at upgrade.
	// Keep the source at the count reserved for the baseline.
	return source.NodeCountDefault != nil && target.NodeCountDefault != nil &&
		poolDefault(source) == poolDefault(base) &&
		upgradeCountFits(source, poolDefault(source)) && upgradeCountFits(target, poolDefault(source)) &&
		upgradeCountFits(target, poolDefault(target))
}

func checkUpgradePoolCounts(p, q k0rdent.ClusterTypeNodePool, initial int, layout PoolWalkthroughLayout) bool {
	counts := []int{initial}
	if layout.Grown > 0 {
		switch p.Id {
		case layout.Primary:
			counts = append(counts, layout.grownFrom(), layout.Grown)
		case layout.Secondary:
			counts = append(counts, layout.SecondMinimum)
		}
	}
	for _, count := range counts {
		if !upgradeCountFits(p, count) || !upgradeCountFits(q, count) {
			return false
		}
	}
	return true
}

func upgradeCountFits(p k0rdent.ClusterTypeNodePool, count int) bool {
	return count >= poolMinimum(p) && poolFits(p, count)
}

func (w walkthroughRun) proveVersionUpgrade(ctx context.Context, dir string, f walkthrough.Tfvars, pair hardwareVersionPair) error {
	if !w.versionUpgradeEnabled() {
		return nil
	}
	r := w.runner
	const step = HardwareVersionUpgradeStep
	if pair.err != nil {
		pair.skip = fmt.Sprintf("could not select a cluster type upgrade. %v", pair.err)
	}
	if pair.to == uuid.Nil {
		r.result("SKIP", filepath.Base(r.dir)+"/"+step, pair.skip)
		return nil
	}
	start := time.Now()
	detail, err := w.upgradeWorkerCluster(ctx, dir, f, pair)
	switch {
	case ctx.Err() != nil || errors.Is(err, errStopped):
		r.result("STOP", filepath.Base(r.dir)+"/"+step, "interrupted")
		return errStopped
	case err != nil:
		r.failStep(step, err)
	default:
		r.passPoolStep(step, fmt.Sprintf("%s in %s", detail, time.Since(start).Round(time.Millisecond)))
	}
	return err
}

func (w walkthroughRun) upgradeWorkerCluster(ctx context.Context, dir string, f walkthrough.Tfvars, pair hardwareVersionPair) (string, error) {
	state, err := readWalkthroughCluster(w.runner, dir, "")
	if err != nil {
		return "", err
	}
	api, err := walkthroughClient(w.runner.env)
	if err != nil {
		return "", err
	}
	before, err := w.readUpgradeCluster(ctx, api, state.ID, pair.from)
	if err != nil {
		return "", err
	}
	if !strings.HasSuffix(pointed(before.NextAvailableClusterTypeVersion), clusterTypeVersionPath+pair.to.String()) {
		return "", fail("cluster %s doesn't report %s as the next available version", state.ID, pair.to)
	}
	if fillErr := w.configureUpgradeTarget(dir, f, pair.to); fillErr != nil {
		return "", fillErr
	}
	readyBy, err := w.applyVersionUpgrade(ctx, dir, state.ID, pair.to)
	if err != nil {
		return "", err
	}
	after, err := w.readUpgradeCluster(ctx, api, state.ID, pair.to)
	if err != nil {
		return "", err
	}
	if *after.Uid != *before.Uid || *after.NodeCount != *before.NodeCount {
		return "", fail("the upgrade changed the cluster UID or node count")
	}
	nodes := walkthroughNodes{dir: dir, runner: w.runner, pick: w.pick}
	if err := nodes.awaitReady(ctx, state.ID, readyBy); err != nil {
		return "", err
	}
	if err := w.runner.step(ctx, HardwareVersionUpgradeStep+"-replan", dir, tfAction{operation: tfPlan, detailed: true}); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s to %s, one accepted provider upgrade request, same cluster UID and %d nodes, Ready Node, empty plan", pair.from, pair.to, *after.NodeCount), nil
}

func (w walkthroughRun) configureUpgradeTarget(dir string, f walkthrough.Tfvars, version uuid.UUID) error {
	// Upgrading a ClusterType retains the cluster's pool metadata. Keep the
	// source defaults in this walkthrough's HCL even when the target has new ones.
	defaults, err := w.runner.output(dir, tfAction{operation: tfOutput, format: tfJSON, name: "pool_check_defaults"})
	if err != nil {
		return err
	}
	f.Settings["pool_check_source_defaults"] = json.RawMessage(defaults)
	f.Settings["cluster_type_version"] = version.String()
	return w.fillFromShipped(dir, f)
}

func (w walkthroughRun) readUpgradeCluster(ctx context.Context, api *k0rdent.ClientWithResponses, id string, version uuid.UUID) (k0rdent.Cluster, error) {
	var row k0rdent.Cluster
	err := getInto(ctx, &row, func(ctx context.Context) (*http.Response, error) {
		return api.GetCluster(ctx, w.pick.Region, w.pick.Project, id, nil)
	})
	if err != nil {
		return row, err
	}
	if pointed(row.State) != k0rdent.ClusterStateActive || !strings.HasSuffix(pointed(row.ClusterType), clusterTypeVersionPath+version.String()) {
		return row, fail("cluster %s is %s on %q, want active on version %s", id, pointed(row.State), pointed(row.ClusterType), version)
	}
	if pointed(row.Uid) == uuid.Nil || pointed(row.NodeCount) <= 0 {
		return row, fail("cluster %s has no UID or positive node count", id)
	}
	return row, nil
}

func (w walkthroughRun) applyVersionUpgrade(ctx context.Context, dir, id string, to uuid.UUID) (_ time.Time, err error) {
	const file = "version-upgrade.tfplan"
	defer func() { err = errors.Join(err, removePlannedFile(filepath.Join(dir, file))) }()
	if err = w.planVersionUpgrade(ctx, dir, file, to); err != nil {
		return time.Time{}, err
	}
	name := filepath.Base(w.runner.dir) + ".ndjson"
	recording, err := openRunFile(filepath.Dir(w.runner.dir), name, os.O_RDONLY)
	if err != nil {
		return time.Time{}, err
	}
	defer recording.Close()
	if _, err = recording.Seek(0, io.SeekEnd); err != nil {
		return time.Time{}, err
	}
	readyBy := time.Now().Add(HardwareUpgradeTimeout())
	if err = w.runner.step(ctx, HardwareVersionUpgradeStep+"-apply", dir, tfAction{operation: tfApply, file: file}); err != nil {
		return time.Time{}, err
	}
	path := fmt.Sprintf("/v1/regions/%s/projects/%s/compute/clusters/%s/upgrade", w.pick.Region, w.pick.Project, id)
	return readyBy, checkUpgradeRequest(recording, path, to)
}

func checkUpgradeRequest(recording io.Reader, path string, to uuid.UUID) error {
	lines := bufio.NewScanner(recording)
	lines.Buffer(make([]byte, 64<<10), 1<<24)
	cluster := strings.TrimSuffix(path, "/upgrade")
	count, matched := 0, false
	for lines.Scan() {
		var row struct {
			Method, Path string
			Status       int
			UpgradeTo    string `json:"upgradeTo"`
		}
		if err := json.Unmarshal(lines.Bytes(), &row); err != nil {
			return fmt.Errorf("read the provider upgrade recording: %w", err)
		}
		if row.Method == http.MethodPost && strings.Contains(row.Path, "/compute/clusters/") && strings.HasSuffix(row.Path, "/upgrade") {
			count++
			matched = strings.HasSuffix(row.Path, path) && row.UpgradeTo == to.String() && row.Status == http.StatusOK
		} else if row.Method != http.MethodGet && (strings.HasSuffix(row.Path, cluster) || strings.Contains(row.Path, cluster+"/")) {
			return fail("the provider upgrade apply sent an unexpected %s to the cluster", row.Method)
		}
	}
	if err := lines.Err(); err != nil {
		return err
	}
	if count != 1 || !matched {
		return fail("want exactly one provider upgrade request for this cluster to %s accepted by the API; recorded %d upgrade requests", to, count)
	}
	return nil
}

func (w walkthroughRun) planVersionUpgrade(ctx context.Context, dir, file string, version uuid.UUID) error {
	r := w.runner
	if err := r.step(ctx, HardwareVersionUpgradeStep+"-plan", dir, tfAction{operation: tfPlan, file: file}); err != nil {
		return err
	}
	raw, err := r.output(dir, tfAction{operation: tfShow, file: file})
	if err != nil {
		return err
	}
	return checkVersionPlan(raw, version)
}

func checkVersionPlan(raw []byte, version uuid.UUID) error {
	plan, err := readSavedPlan(raw)
	if err != nil {
		return err
	}
	if plan.Errored || plan.Complete != nil && !*plan.Complete || len(plan.Deferred)+len(plan.Actions)+len(plan.DeferredActions) > 0 {
		return fail("the cluster type upgrade plan is incomplete or has action invocations")
	}
	update := false
	for _, r := range plan.Resources {
		if r.does("no-op") || r.does("read") {
			continue
		}
		if r.Address != resourceName(clusterAddress) || !r.does("update") ||
			!strings.HasSuffix(text(r.Change.After["cluster_type"]), clusterTypeVersionPath+version.String()) {
			return fail("the cluster type upgrade plan proposes %v for %s; want only a cluster version update", r.Change.Actions, r.Address)
		}
		update = true
	}
	if !update {
		return fail("the cluster type upgrade plan has no cluster update")
	}
	return nil
}

func (n *walkthroughNodes) awaitReady(ctx context.Context, id string, deadline time.Time) (err error) {
	limit, err := nodeWait()
	if err != nil {
		return err
	}
	start := time.Now()
	if nodeDeadline := start.Add(limit); nodeDeadline.Before(deadline) {
		deadline = nodeDeadline
	}
	wait, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	download, err := n.nodeConfigDownload()
	if err != nil {
		return err
	}
	config := nodeConfig{}
	defer func() { err = errors.Join(err, config.clear()) }()
	last := "no Ready Node"
	for wait.Err() == nil {
		items, seen, err := n.readWorkloadNodes(wait, download, id, &config)
		seen, err = config.retryAccess(seen, err, start, deadline.Sub(start))
		if err != nil && wait.Err() == nil {
			return err
		}
		if slices.ContainsFunc(items, readyWorkloadNode) && wait.Err() == nil {
			return nil
		}
		last = cmp.Or(seen, last)
		if sleep(wait, config.pause(time.Since(start))) != nil {
			break
		}
	}
	if ctx.Err() != nil {
		return errStopped
	}
	return fail("cluster %s: %s before the readiness deadline", id, last)
}

func readyWorkloadNode(node walkthroughNode) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == "Ready" && condition.Status == "True" {
			return node.Metadata.Name != ""
		}
	}
	return false
}

func (c *workerCluster) upgradeAfterClaim(ctx context.Context, reclaimErr error) error {
	if c.claim && c.upgrade.to != uuid.Nil {
		if !c.passed[claimMade] || reclaimErr != nil {
			err := fail("the cluster upgrade needs the workload volume check and reclamation to finish")
			c.runner.failStep(HardwareVersionUpgradeStep, err)
			return err
		}
		if err := c.runner.dropStorageClaim(c.dir); err != nil {
			c.runner.failStep(HardwareVersionUpgradeStep, err)
			return err
		}
	}
	return c.proveVersionUpgrade(ctx, c.dir, c.vars, c.upgrade)
}

package realapi

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	tfjson "github.com/hashicorp/terraform-json"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/quota"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

func (w walkthroughRun) configureHardwareBaseline(dir string, f *walkthrough.Tfvars) error {
	host := w.hw.hostPool
	if w.mode == hwFake {
		f.Values["cluster_type"] = w.hw.fakeBaselineType()
		host = "control-plane"
	}
	if err := w.pinClusterType(context.Background(), f); err != nil {
		return err
	}
	if !w.hw.baselineFallback {
		return nil
	}
	// The published example sizes the first worker. A hardware type can
	// have none that take a host; the group accepts other catalog pools.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	const name = "main.tf"
	raw, err := root.ReadFile(name)
	if err != nil {
		return err
	}
	cfg := strings.ReplaceAll(string(raw), "length(local.worker_pools) > 0", "length(local.node_pools) > 0")
	cfg = strings.ReplaceAll(cfg, "local.worker_pools[0].id", "local.hardware_host_pool.id")
	cfg = strings.ReplaceAll(cfg, "local.worker_counts[local.hardware_host_pool.id]", "lookup(var.worker_counts, local.hardware_host_pool.id, coalesce(local.hardware_host_pool.node_count_min, 0))")
	cfg += `
locals {
  hardware_host_pool = [for p in local.node_pools : p if p.id == ` + strconv.Quote(host) + `][0]
}
`
	return root.WriteFile(name, []byte(cfg), 0o600)
}

func (w walkthroughRun) prepareHardwareConfig(dir string, f *walkthrough.Tfvars) error {
	w.hw.switches(f, w.mode)
	if err := errors.Join(w.configureHardwareBaseline(dir, f), raiseTimeouts(dir, getenv("OPERATION_TIMEOUT"))); err != nil {
		return err
	}
	if f.Build["vpc_peering"] && f.Build["security_group"] {
		return preparePeeringProbe(dir)
	}
	return nil
}

var walkthroughTimeout = regexp.MustCompile(`(?m)^(\s+(?:create|update|delete)\s+= )"([0-9a-z]+)"$`)

// raiseTimeouts gives a hardware run's copy of a walkthrough the run's own time
// limit where the example has a shorter one. On hardware a create or an added
// server can take longer than the 3 hours full/ allows.
func raiseTimeouts(dir, limit string) error {
	if limit == "" {
		return nil
	}
	long, err := time.ParseDuration(limit)
	if err != nil {
		return fmt.Errorf("%s is no duration: %w", envVar("OPERATION_TIMEOUT"), err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	const name = "main.tf"
	raw, err := root.ReadFile(name)
	if err != nil {
		return err
	}
	raised := walkthroughTimeout.ReplaceAllStringFunc(string(raw), func(line string) string {
		parts := walkthroughTimeout.FindStringSubmatch(line)
		if own, err := time.ParseDuration(parts[2]); err != nil || own >= long {
			return line
		}
		return parts[1] + strconv.Quote(limit)
	})
	return root.WriteFile(name, []byte(raised), 0o600)
}

func (hw *hwRun) fakeBaselineType() string {
	switch {
	case hw.noWorkerPool:
		return controlPlaneOnlyType
	case !hw.on("cluster"):
		return fakePoolMetadataType
	default:
		return hardwareFakeType(hw.layout)
	}
}

// ProjectNodeHeadroom reads the enforced node limit shared by both hardware entry points.
func ProjectNodeHeadroom(ctx context.Context, api *k0rdent.ClientWithResponses, org, project string) (*int64, error) {
	reader := quota.Catalog{Wire: api.ClientInterface}
	view, err := reader.GetProjectQuota(ctx, org, project)
	if err != nil {
		return nil, projectQuotaReadError(ctx, err)
	}
	return quotaHeadroom(view)
}

func quotaHeadroom(view k0rdent.TenantQuotaView) (*int64, error) {
	for _, dimension := range view.Dimensions {
		if dimension.Dimension != "node_count" {
			continue
		}
		if (dimension.Enforced && dimension.Headroom == nil) ||
			(dimension.OverLimit && dimension.Headroom != nil && *dimension.Headroom != 0) {
			return nil, errors.New("project quota has no unambiguous measured node_count headroom")
		}
		if dimension.Enforced {
			return dimension.Headroom, nil
		}
	}
	return nil, nil
}

// NodeQuota is what the platform enforces for the nodes of one project. A project
// can have a limit of its own, share its organization's, or have both. All of it
// is nil if nothing is enforced.
type NodeQuota struct {
	// Limit is the lowest limit. The project never has more nodes than that.
	Limit *int64
	// Headroom is the minimum number of nodes available across all applicable quota
	// scopes.
	Headroom *int64
	// Scope is the one that leaves the least, with its own limit and usage. An
	// organization's usage includes its other projects.
	Scope k0rdent.QuotaViewScope
	// Used reports usage relative to Limit, or nil if the platform omits usage. If
	// Scope has a higher limit, only usage above the difference between the limits
	// counts.
	Used *int64
}

// Shared is whether the usage includes other projects.
func (q NodeQuota) Shared() bool { return q.Scope.Scope == k0rdent.QuotaViewScopeScopeTenant }

// Where names the scope for a report.
func (q NodeQuota) Where() string {
	if q.Shared() {
		return "organization"
	}
	return "project"
}

// ProjectNodeQuota reads the node quota that is enforced for a project.
func ProjectNodeQuota(ctx context.Context, api *k0rdent.ClientWithResponses, org, project string) (NodeQuota, error) {
	view, err := quota.Catalog{Wire: api.ClientInterface}.GetProjectQuota(ctx, org, project)
	if err != nil {
		return NodeQuota{}, projectQuotaReadError(ctx, err)
	}
	headroom, err := quotaHeadroom(view)
	if err != nil || headroom == nil {
		return NodeQuota{}, err
	}
	for _, dimension := range view.Dimensions {
		if dimension.Dimension == "node_count" {
			return nodeQuota(*headroom, dimension.Scopes), nil
		}
	}
	return NodeQuota{}, nil
}

func nodeQuota(headroom int64, scopes []k0rdent.QuotaViewScope) NodeQuota {
	q := NodeQuota{Headroom: &headroom}
	least := int64(math.MaxInt64)
	for _, scope := range scopes {
		if scope.Limit == nil {
			continue
		}
		if q.Limit == nil || *scope.Limit < *q.Limit {
			q.Limit = scope.Limit
		}
		// Give missing usage priority so the other scope's usage can't be mistaken for
		// the total.
		leaves := int64(-1)
		if scope.Used != nil {
			leaves = *cmp.Or(scope.Headroom, new(max(0, *scope.Limit-*scope.Used)))
		}
		if leaves < least || leaves == least && scope.Scope == k0rdent.QuotaViewScopeScopeProject {
			least, q.Scope = leaves, scope
		}
	}
	if q.Limit != nil && q.Scope.Used != nil {
		q.Used = new(max(0, *q.Scope.Used-(*q.Scope.Limit-*q.Limit)))
	}
	return q
}

func projectQuotaReadError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	failure, ok := errors.AsType[*k0rdent.APIError](err)
	switch {
	case !ok || failure.StatusCode == 0 || errors.Is(err, k0rdent.ErrTokenMint):
		return errors.New("read project quota failed")
	case failure.StatusCode != http.StatusOK:
		return fmt.Errorf("read project quota: HTTP %d", failure.StatusCode)
	case failure.Message != "":
		// The SDK discards HTTP 200 error bodies and supplies its own validation message.
		return fmt.Errorf("invalid project quota response: %s", failure.Message)
	default:
		return errors.New("project quota response is not a JSON quota view")
	}
}

func (hw *hwRun) quotaOrganization(ctx context.Context, api *k0rdent.ClientWithResponses,
	read func(context.Context, func(context.Context) (*http.Response, error)) ([]byte, error)) (string, error) {
	if org := cmp.Or(os.Getenv("REAL_API_ORGANIZATION_ID"), os.Getenv("REAL_API_ORGANIZATION")); org != "" {
		return org, nil
	}
	projects, err := readCatalog(ctx, "projects", func(ctx context.Context, offset int) (*http.Response, error) {
		off, limit, err := pageOf(offset)
		if err != nil {
			return nil, err
		}
		return api.ListProjects(ctx, &k0rdent.ListProjectsParams{Offset: off, Limit: limit})
	}, read)
	if err == nil {
		for _, p := range projects {
			if org := field(p, "organizationId"); field(p, "id") == hw.project && org != "" {
				return org, nil
			}
		}
	}
	return "", errors.New("could not find the project's organization. Set REAL_API_ORGANIZATION_ID for the quota check")
}

func (hw *hwRun) nodeBudget(ctx context.Context, api *k0rdent.ClientWithResponses) (int64, error) {
	if os.Getenv(poolcapacity.SourceSetting) != "" {
		return preflightRead(ctx, hw.preflightRetry, func(ctx context.Context) (int64, error) {
			pool, total, err := poolcapacity.ReadReservation(ctx, os.Getenv, nil)
			return min(pool.Required, total), err
		})
	}
	org, err := hw.quotaOrganization(ctx, api, hw.preflightGet)
	if err != nil {
		return 0, err
	}
	reader := quota.Catalog{Wire: api.ClientInterface}
	view, err := preflightRead(ctx, hw.preflightRetry, func(ctx context.Context) (k0rdent.TenantQuotaView, error) {
		return reader.GetProjectQuota(ctx, org, hw.project)
	})
	if err != nil {
		return 0, projectQuotaReadError(ctx, err)
	}
	headroom, err := quotaHeadroom(view)
	if err != nil {
		return 0, err
	}
	budget := int64(math.MaxInt64)
	if raw := os.Getenv("REAL_API_NODE_BUDGET"); raw != "" {
		if budget, err = strconv.ParseInt(raw, 10, 64); err != nil || budget < 0 {
			return 0, errors.New("REAL_API_NODE_BUDGET must be a nonnegative integer")
		}
	} else if headroom == nil {
		return 0, errors.New("set REAL_API_NODE_BUDGET to the node count the project owner agreed to")
	}
	if headroom != nil {
		budget = min(budget, *headroom)
	}
	return budget, nil
}

func (hw *hwRun) preflightWalkthrough(ctx context.Context, api *k0rdent.ClientWithResponses) error {
	version, err := hw.currentClusterVersion(ctx, api, hw.region, hw.clusterType)
	if err != nil {
		return err
	}
	hw.clusterVersion = version.String()
	hw.o.good("cluster type %s version %s", hw.clusterType, hw.clusterVersion)
	if !hw.on("cluster") && !hw.on("instance_group") {
		hw.layout.Skip = "cluster build is off"
		return nil
	}
	ct, err := preflightJSON[k0rdent.ClusterType](ctx, hw, func(ctx context.Context) (*http.Response, error) {
		return api.GetClusterTypeVersion(ctx, hw.region, hw.clusterType, version)
	})
	if err != nil {
		return fail("could not read the pool layout for cluster type %s version %s: %v", hw.clusterType, version, err)
	}
	if ct.Status != k0rdent.ClusterTypeVersionStatusAvailable || ct.VersionId == nil || *ct.VersionId != version {
		return fail("cluster type %s version %s is not available in %s", hw.clusterType, version, hw.region)
	}
	budget, err := hw.nodeBudget(ctx, api)
	if err != nil {
		return err
	}
	return hw.planWalkthrough(ct.NodePools, budget)
}

func (hw *hwRun) currentClusterVersion(ctx context.Context, api *k0rdent.ClientWithResponses, region, typ string) (uuid.UUID, error) {
	ct, err := preflightJSON[k0rdent.ClusterType](ctx, hw, func(ctx context.Context) (*http.Response, error) {
		return api.GetClusterType(ctx, region, typ, nil)
	})
	if err != nil {
		return uuid.Nil, fail("could not read the current version of cluster type %s in %s: %v", typ, region, err)
	}
	if ct.VersionId == nil || *ct.VersionId == uuid.Nil || ct.Status != k0rdent.ClusterTypeVersionStatusAvailable {
		return uuid.Nil, fail("cluster type %s has no available current version in %s", typ, region)
	}
	return *ct.VersionId, nil
}

func (w walkthroughRun) pinClusterType(ctx context.Context, f *walkthrough.Tfvars) error {
	version := w.hw.clusterVersion
	if w.mode == hwFake {
		api, err := walkthroughClient(w.runner.env)
		if err != nil {
			return fail("could not open the fake cluster type catalog: %v", err)
		}
		region, typ := w.pick.Region, field(f.Values, "cluster_type")
		pinned, err := w.hw.currentClusterVersion(ctx, api, region, typ)
		if err != nil {
			return fail("fake cluster type pin: %v", err)
		}
		version = pinned.String()
	}
	f.Settings["cluster_type_version"] = version
	return nil
}

func (hw *hwRun) planWalkthrough(pools []k0rdent.ClusterTypeNodePool, budget int64) error {
	pools = sortedPools(pools)
	hw.noWorkerPool = !slices.ContainsFunc(pools, func(p k0rdent.ClusterTypeNodePool) bool {
		return p.Role == k0rdent.NodePoolRoleWorker
	})
	_, hw.hostPool = baselinePools(pools)
	hw.baselineFallback = baselineNeedsFallback(pools, hw.hostPool)
	hw.groupGrows = groupCanGrow(pools, hw.hostPool)
	hw.pools = pools
	if hw.claim {
		budget = min(budget, maxClaimServers)
	}
	hw.budget = budget
	hw.layout = PlanPoolWalkthrough(pools, hw.on("cluster"), hw.on("instance_group"), budget)
	if !hw.claim { // the claim's pod needs its worker all along
		hw.layout = hw.layout.OrGrowthFromZero(pools)
	}
	if hw.layout.Baseline > budget {
		return fail("hardware walkthrough needs %d nodes, above the %d-node project budget", hw.layout.Baseline, budget)
	}
	if why := cmp.Or(hw.layout.Skip, hw.layout.GrowSkip); hw.claim && (why != "" || hw.layout.Control == "") {
		return fail("%s=1 has to grow a worker beside one control-plane node: %s", StorageClaimVariable, cmp.Or(why, "no control-plane pool runs one node by default"))
	}
	hw.o.good("hardware walkthrough needs up to %d nodes within the %d-node project budget", hw.layout.Peak(), budget)
	if hw.layout.Skip != "" {
		hw.r.result("SKIP", "pool metadata", hw.layout.Skip)
		return nil
	}
	if hw.layout.GrowSkip != "" {
		hw.r.result("SKIP", "pool metadata growth", hw.layout.GrowSkip)
	}
	return need("kubectl")
}

// StorageClaimVariable enables the `make live-storage` checks on the hardware
// run's worker cluster when set to 1.
const StorageClaimVariable = "REAL_API_STORAGE_CLAIM"

// StorageClaimSkip starts the SKIP line of a run whose region has no storage.
const StorageClaimSkip = "storage claim"

// maxClaimServers is the most servers a run with the storage claim holds at
// once, whatever budget or quota it's given.
const maxClaimServers = 3

// FreeServers, when set, reads how many servers the landscape can give now.
// Without it the run relies on the project's quota and on its own count.
var FreeServers func(context.Context) (int64, error)

const (
	applyStepSuffix  = "-apply"
	replanStepSuffix = "-replan"
	poolStep         = fullEverything + "-pool-"
	poolCreateNodes  = poolStep + "create-nodes"
	poolUpdateApply  = poolStep + "update-apply"
	poolGrowApply    = poolStep + "grow-apply"
	workerServers    = hardwareMetadataDir + "-servers"
	growServers      = poolStep + "grow-servers"
	updateRetry      = poolStep + "update-retry-apply"
	labelsUpdated    = "the updated labels"
	claimRunning     = "storage-claim-still-running"
	workerInit       = hardwareMetadataDir + "-init"
	workerApply      = hardwareMetadataDir + applyStepSuffix
	workerReplan     = hardwareMetadataDir + replanStepSuffix
	workerRetry      = hardwareMetadataDir + "-retry-apply"
	workerAlone      = hardwareMetadataDir + "-retry-alone-apply"
	workerDestroy    = hardwareMetadataDir + "-destroy"
	workerGone       = hardwareMetadataDir + "-nothing-left"
	workerTargets    = poolStep + "targets"
	claimMade        = "storage-claim-create"
	claimBound       = "storage-claim-bound"
	claimChecks      = "storage-claim-checks"
	claimReplan      = "storage-claim-replan"
	claimDestroyed   = "storage-claim-destroy"
	workerReady      = "a working cluster"
	workerReplanFile = "replan.tfplan"
)

// WorkerClusterChecks names every result a run with REAL_API_STORAGE_CLAIM=1
// has to report as PASS. The full example's own cluster comes first, then the
// worker cluster.
func WorkerClusterChecks() []string {
	var names []string
	for _, step := range []string{
		"look", fullEverything + applyStepSuffix, fullEverything + replanStepSuffix, fullEverything + "-destroy",
		workerServers, workerInit, workerApply, workerReplan, claimMade, claimBound, claimChecks, claimReplan, workerTargets,
		poolStep + "create-state", poolCreateNodes,
		poolUpdateApply, poolStep + "update-replan", poolStep + "update-state", poolStep + "update-nodes",
		growServers, poolGrowApply, poolStep + "grow-replan", poolStep + "grow-state", poolStep + "grow-nodes", poolStep + "grow-worker",
		nodeLocalStep + replanStepSuffix, nodeLocalStep, claimRunning,
		workerDestroy, claimDestroyed, workerGone, "look-destroy",
	} {
		names = append(names, "real/"+step)
	}
	return names
}

// workerCluster is one cluster with a labeled worker. It runs the checks of
// the pool metadata cluster and of make live-storage. A failed check doesn't
// stop the ones that don't need it.
type workerCluster struct {
	walkthroughRun
	repo, dir string
	vars      walkthrough.Tfvars
	upgrade   hardwareVersionPair
	layout    poolCheck
	pools     map[string]*walkthroughPool
	nodes     *walkthroughNodes
	claim     bool
	passed    map[string]bool
	stopped   bool
	// claimPlans holds what each judged plan said about the claim and its pod.
	claimPlans []claimPlan
}

type claimPlan struct {
	step   string
	faults []string
}

// plan requires a clean replan. It reports claim issues separately so a failed
// claim doesn't also fail the pool checks.
func (c *workerCluster) plan(ctx context.Context, name string, needs []string) {
	c.record(ctx, name, needs, func() error { return c.cleanPlan(ctx, name, c.dir, workerReplanFile) })
	_ = os.Remove(filepath.Join(c.dir, workerReplanFile))
}

func (c *workerCluster) noteClaim(step string, faults []string) {
	c.claimPlans = append(c.claimPlans, claimPlan{strings.TrimSuffix(step, replanStepSuffix), faults})
}

// claimHeld says whether every plan so far left the claim and its pod alone,
// with both checks passing. The named step has to be the last one judged.
func (c *workerCluster) claimHeld(last string) (string, error) {
	var faults []string
	for _, p := range c.claimPlans {
		for _, fault := range p.faults {
			faults = append(faults, p.step+": "+fault)
		}
	}
	if len(faults) > 0 {
		return "", errors.New(strings.Join(faults, ", "))
	}
	if n := len(c.claimPlans); n == 0 || c.claimPlans[n-1].step != last {
		return "", fail("no plan of %s to read", last)
	}
	return "claim_bound and pod_running hold in the plan of " + last + ", which changes neither the claim nor the pod", nil
}

// record runs a check once its prerequisites pass. The check reports its own
// result. If it can't run, record reports a failure and names the missing
// prerequisite.
func (c *workerCluster) record(ctx context.Context, name string, needs []string, check func() error) {
	if c.stopped {
		return
	}
	for _, need := range needs {
		if !c.passed[need] {
			c.runner.failStep(name, fail("not checked, because it needs %s, which didn't pass", need))
			return
		}
	}
	err := check()
	c.stopped = errors.Is(err, errStopped) || ctx.Err() != nil
	c.passed[name] = err == nil
}

func (c *workerCluster) step(ctx context.Context, name string, needs []string, action tfAction) {
	c.record(ctx, name, needs, func() error {
		if action.operation == tfApply {
			return c.apply(ctx, name, c.dir)
		}
		return c.runner.step(ctx, name, c.dir, action)
	})
}

func (c *workerCluster) verify(ctx context.Context, name string, needs []string, check func() (string, error)) {
	c.record(ctx, name, needs, func() error {
		detail, err := check()
		if err == nil {
			c.runner.passPoolStep(name, detail)
		} else if ctx.Err() == nil {
			c.runner.failStep(name, err)
		}
		return err
	})
}

func (w walkthroughRun) runWorkerCluster(ctx context.Context, repo string) error {
	c := &workerCluster{walkthroughRun: w, repo: repo, dir: filepath.Join(w.runner.dir, hardwareMetadataDir), passed: map[string]bool{}}
	c.nodes = &walkthroughNodes{dir: c.dir, runner: c.runner, pick: c.pick}
	c.onClaim = c.noteClaim
	c.verify(ctx, workerServers, nil, func() (string, error) { return c.takeOver(ctx) })
	if c.stopped {
		return errStopped
	}
	if !c.passed[workerServers] {
		c.runner.failStep(workerApply, fail("not created, because %s didn't pass", workerServers))
		return nil
	}
	if err := c.prepareFiles(ctx); err != nil {
		c.runner.failStep(workerApply, err)
		return nil
	}
	c.create(ctx)
	c.checkLabels(ctx)
	c.grow(ctx)
	c.record(ctx, nodeLocalStep, []string{poolGrowApply, workerTargets}, func() error {
		if c.nodes.worker == "" {
			missing := fail("not checked, because no worker Node was seen")
			c.runner.failStep(nodeLocalStep, missing)
			return missing
		}
		return c.checkNodeLocalTaint(ctx, c.dir, c.layout.Primary, c.pools[c.layout.Primary], c.nodes)
	})
	if c.claim {
		c.verify(ctx, claimRunning, []string{claimMade}, func() (string, error) { return c.claimHeld(nodeLocalStep) })
	}
	c.remember(fullEverything, c.dir, c.vars)
	c.destroy(ctx)
	if c.stopped || ctx.Err() != nil {
		return errStopped
	}
	return nil
}

// takeOver makes sure the full example's servers are free before this cluster
// asks for any. Both at once would need more than the run may hold.
func (c *workerCluster) takeOver(ctx context.Context) (string, error) {
	full := filepath.Join(c.runner.dir, fullEverything)
	if c.mode != hwReal {
		if c.hw.holds(full) {
			return "", fail("%s still holds servers", fullEverything)
		}
		return "the full example is gone", nil
	}
	if c.hw.holds(full) {
		c.hw.cleanupDir(ctx, full)
	}
	return c.waitForRoom(ctx, c.hw.layout.Create)
}

// waitForRoom waits until the platform can give this many more servers: under
// the run's own limit, within the project's quota, and free on the landscape.
// An object that's gone from the lists can still hold its quota.
func (w walkthroughRun) waitForRoom(ctx context.Context, need int64) (string, error) {
	if w.mode != hwReal {
		return "the fake has room", nil
	}
	wait, err := seconds("REAL_API_CAPACITY_WAIT", int(hardwareturn.ServerWait/time.Second))
	if err != nil {
		return "", err
	}
	deadline, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for {
		detail, short := w.hw.room(deadline, need)
		if short == nil {
			return detail, nil
		}
		if sleep(deadline, 5*time.Second) != nil {
			if ctx.Err() != nil {
				return "", errStopped
			}
			return "", fail("no room for %d more servers after %s: %v", need, took(wait), short)
		}
	}
}

// awaitServers waits for the servers a step is about to ask for. The platform
// accepts a create or a growth that it has no server for, and fails it later.
func (w walkthroughRun) awaitServers(ctx context.Context, step string, need int64) error {
	if w.mode != hwReal {
		return nil
	}
	detail, err := w.waitForRoom(ctx, need)
	switch {
	case err == nil:
		w.runner.passPoolStep(step, detail)
	case !errors.Is(err, errStopped):
		w.runner.failStep(step, err)
	}
	return err
}

// reservedRoom checks whether the reservation has `need` free servers and
// enough capacity for those servers plus the `held` servers.
func reservedRoom(ctx context.Context, held, need int64) (string, error) {
	pool, total, err := poolcapacity.ReadReservation(ctx, os.Getenv, nil)
	if err != nil {
		return "", err
	}
	if held+need > min(total, pool.Required) || pool.Free < need {
		return "", fail("the reservation has %d free Machines of %d, holds %d for this run and needs %d more", pool.Free, total, held, need)
	}
	return fmt.Sprintf("needs %d more, holds %d, %d free reserved Machines", need, held, pool.Free), nil
}

func (hw *hwRun) room(ctx context.Context, need int64) (string, error) {
	api, err := hw.reader()
	if err != nil {
		return "", err
	}
	held, err := hw.serversHeld(ctx, api)
	if err != nil {
		return "", err
	}
	most := hw.budget
	if hw.claim {
		most = maxClaimServers
	}
	if held+need > most {
		return "", fail("this run still holds %d servers of its %d", held, most)
	}
	if os.Getenv(poolcapacity.SourceSetting) != "" {
		return reservedRoom(ctx, held, need)
	}
	org, err := hw.quotaOrganization(ctx, api, get)
	if err != nil {
		return "", err
	}
	headroom, err := ProjectNodeHeadroom(ctx, api, org, hw.project)
	if err != nil {
		return "", err
	}
	quota := "no node quota on the project"
	if headroom != nil {
		if *headroom < need {
			return "", fail("the project's quota has room for %d", *headroom)
		}
		quota = fmt.Sprintf("quota for %d", *headroom)
	}
	free := "free servers not read"
	if FreeServers != nil {
		n, err := FreeServers(ctx)
		if err != nil {
			return "", err
		}
		if n < need {
			return "", fail("the landscape has %d free servers", n)
		}
		free = fmt.Sprintf("%d free servers", n)
	}
	return fmt.Sprintf("needs %d more, holds %d, %s, %s", need, held, quota, free), nil
}

// serversHeld adds up the servers of every cluster and host group the platform
// lists for this run, the ones being deleted too.
func (hw *hwRun) serversHeld(ctx context.Context, api *k0rdent.ClientWithResponses) (int64, error) {
	var held int64
	for _, collection := range (projectInventory{c: api, region: hw.region, project: hw.project}).serverHolders() {
		rows, err := collection.inventoryList.rows(ctx)
		if err != nil {
			return 0, err
		}
		for _, row := range rows {
			if !strings.HasPrefix(row.ID, hw.id) {
				continue
			}
			for _, pool := range row.NodePools {
				// A cluster's pool has nodeCount, a host group's desiredCount.
				held += pool.NodeCount + pool.DesiredCount
			}
		}
	}
	return held, nil
}

// nothingLeft gives the platform a few minutes to drop what a destroy removed.
func (c *workerCluster) nothingLeft(ctx context.Context) error {
	wait, err := seconds("REAL_API_LEFTOVER_WAIT", 1800)
	if err != nil {
		return err
	}
	deadline, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for {
		left, unread := c.hw.landscapeLeft()
		exact, unreadExact := c.hw.stillThere(deadline)
		left, unread = append(left, exact...), append(unread, unreadExact...)
		if len(left)+len(unread) == 0 {
			return nil
		}
		if sleep(deadline, 5*time.Second) != nil {
			if ctx.Err() != nil {
				return errStopped
			}
			return fail("the landscape still has %s", strings.Join(append(left, unread...), ", "))
		}
	}
}

func (c *workerCluster) prepareFiles(ctx context.Context) error {
	if err := os.CopyFS(c.dir, os.DirFS(filepath.Join(c.examples, "full"))); err != nil {
		return err
	}
	c.prefix += "-pool"
	f, layout := c.hardwarePoolConfig()
	if err := c.pinClusterType(ctx, &f); err != nil {
		return err
	}
	c.claim = c.mode == hwReal && !c.hw.noShareTypes
	if c.claim {
		f.Settings["cluster_name"] = c.prefix + "-walkthrough"
		if err := writeStorageClaim(c.repo, c.dir, false); err != nil {
			return err
		}
	}
	c.layout = newPoolCheck(f, layout)
	c.vars = metadataOnly(f)
	c.build = c.vars.Build
	if c.mode == hwReal {
		if err := RecordWalkthroughNames(sweepListFromEnv(os.Getenv), fullEverything, c.vars); err != nil {
			return err
		}
	}
	if err := writePoolConfig(c.dir); err != nil {
		return err
	}
	if err := raiseTimeouts(c.dir, getenv("OPERATION_TIMEOUT")); err != nil {
		return err
	}
	return c.fillFromShipped(c.dir, c.vars)
}

func (c *workerCluster) create(ctx context.Context) {
	var needs []string
	if c.claim {
		c.step(ctx, workerInit, nil, tfAction{operation: tfInit})
		needs = []string{workerInit}
	}
	c.record(ctx, workerApply, needs, func() error {
		c.upgrade = c.pinUpgradeSource(ctx, &c.vars, c.layout)
		if c.upgrade.from != uuid.Nil {
			if err := c.fillFromShipped(c.dir, c.vars); err != nil {
				c.runner.failStep(workerApply, err)
				return err
			}
		}
		return c.apply(ctx, workerApply, c.dir)
	})
	c.passed[workerReady] = c.passed[workerApply]
	if c.claim {
		c.verify(ctx, claimMade, nil, c.checkClaimMade)
		c.withClaim = c.passed[claimMade]
		c.verify(ctx, claimBound, nil, func() (string, error) {
			state, err := c.state()
			if err != nil {
				return "", err
			}
			if !made(state, claimAddress) {
				return "", errors.New("no claim in state that its create finished")
			}
			return boundClaim(stateResource(state, claimAddress))
		})
		c.verify(ctx, claimChecks, []string{claimMade}, func() (string, error) {
			state, err := c.state()
			if err != nil {
				return "", err
			}
			return claimChecksHold(state.Checks)
		})
	}
	c.plan(ctx, workerReplan, []string{workerApply})
	if c.claim {
		c.verify(ctx, claimReplan, []string{workerApply, claimMade}, func() (string, error) { return c.claimHeld(hardwareMetadataDir) })
	}
	if !c.passed[workerApply] {
		c.keepCluster(ctx)
	}
}

// keepCluster saves a cluster whose create apply failed on something else, most
// likely the claim, so the pool checks still run. The failed apply stays failed.
func (c *workerCluster) keepCluster(ctx context.Context) {
	if c.claim && !c.stopped && !c.passed[workerInit] {
		// Without the kubernetes provider the cluster can still be made alone.
		if err := c.runner.dropStorageClaim(c.dir); err != nil {
			c.runner.failStep(workerAlone, err)
			return
		}
		c.step(ctx, workerAlone, nil, tfAction{operation: tfApply})
		c.passed[workerReady] = c.passed[workerAlone]
		return
	}
	state, err := c.state()
	if c.stopped || err != nil || !made(state, resourceName("kubernetes_cluster")+".this[0]") {
		return
	}
	noClaim := c.claim && !c.passed[claimMade]
	if noClaim {
		if err = writeStorageClaim(c.repo, c.dir, true); err != nil {
			c.runner.failStep(workerRetry, err)
			return
		}
	}
	c.step(ctx, workerRetry, nil, tfAction{operation: tfApply})
	c.passed[workerReady] = c.passed[workerRetry]
	if c.stopped || c.passed[workerRetry] || !noClaim {
		return
	}
	if err = c.runner.dropStorageClaim(c.dir); err != nil {
		c.runner.failStep(workerAlone, err)
		return
	}
	c.step(ctx, workerAlone, nil, tfAction{operation: tfApply})
	c.passed[workerReady] = c.passed[workerAlone]
}

func (c *workerCluster) checkLabels(ctx context.Context) {
	c.verify(ctx, workerTargets, []string{workerReady}, func() (string, error) {
		pools, err := c.poolTargets(c.dir, c.layout)
		c.pools = pools
		return "read the ClusterType's own labels and taints for the comparison", err
	})
	c.checkPhase(ctx, "create", []string{workerTargets}, nil)
	c.layout.labels[c.layout.Primary] = updatedWorkerPool
	if c.passed[workerTargets] {
		c.pools[c.layout.Primary].Value = updatedWorkerPool
	}
	c.change(ctx, "update", []string{workerTargets})
	c.checkPhase(ctx, "update", []string{poolUpdateApply}, []string{poolCreateNodes})
	if !c.passed[poolUpdateApply] && c.passed[workerTargets] {
		c.step(ctx, updateRetry, nil, tfAction{operation: tfApply})
		if c.passed[updateRetry] {
			c.checkPhase(ctx, "update", []string{updateRetry}, []string{poolCreateNodes})
		}
	}
	// Growth has to start with the updated labels in state and on the Nodes.
	c.passed[labelsUpdated] = c.passed[poolStep+"update-state"] && c.passed[poolStep+"update-nodes"]
}

func (c *workerCluster) grow(ctx context.Context) {
	l, needs := c.layout, []string{workerTargets, labelsUpdated}
	if l.Secondary != "" && l.SecondMinimum < l.Second {
		c.resize(l.Secondary, l.SecondMinimum)
		c.change(ctx, "drain-system", needs)
		needs = append(needs, poolStep+"drain-system-apply")
	}
	c.verify(ctx, growServers, needs, func() (string, error) { return c.waitForRoom(ctx, int64(l.Grown-l.Initial)) })
	needs = append(needs, growServers)
	c.resize(l.Primary, l.Grown)
	c.change(ctx, "grow", needs)
	c.checkPhase(ctx, "grow", []string{poolGrowApply}, nil)
	if c.mode != hwReal {
		return
	}
	c.verify(ctx, poolStep+"grow-worker", []string{poolStep + "grow-state", poolStep + "grow-nodes"}, func() (string, error) {
		return growthShown(l.PoolWalkthroughLayout)
	})
}

func growthShown(l PoolWalkthroughLayout) (string, error) {
	if l.Control == "" || l.Initial != 1 || l.Grown != 2 {
		return "", fail("worker %s from %d to %d beside control plane %q isn't the growth this run has to show", l.Primary, l.Initial, l.Grown, l.Control)
	}
	return fmt.Sprintf("worker %s grew from %d to %d with %s at one", l.Primary, l.Initial, l.Grown, l.Control), nil
}

func (c *workerCluster) resize(pool string, count int) {
	c.layout.counts[pool] = count
	if c.passed[workerTargets] {
		c.pools[pool].Count = count
	}
}

func (c *workerCluster) change(ctx context.Context, phase string, needs []string) {
	apply := poolStep + phase + applyStepSuffix
	c.record(ctx, apply, needs, func() error {
		if err := c.fillFromShipped(c.dir, c.vars); err != nil {
			c.runner.failStep(apply, err)
			return err
		}
		return c.apply(ctx, apply, c.dir)
	})
	c.plan(ctx, poolStep+phase+replanStepSuffix, []string{apply})
}

func (c *workerCluster) checkPhase(ctx context.Context, phase string, needs, nodeNeeds []string) {
	c.verify(ctx, poolStep+phase+"-state", needs, func() (string, error) {
		_, detail, err := c.poolState(c.dir, c.pools)
		return detail, err
	})
	name := poolStep + phase + "-nodes"
	c.record(ctx, name, append(slices.Clone(needs), nodeNeeds...), func() error {
		cluster, err := readWalkthroughCluster(c.runner, c.dir, "")
		if err == nil {
			err = c.nodes.check(ctx, cluster.ID, phase, c.pools)
		}
		if err != nil {
			c.runner.failStep(name, err)
			return err
		}
		return c.recordPoolNodes(name, phase, c.nodes)
	})
}

func (c *workerCluster) destroy(ctx context.Context) {
	const claimDelete = claimDestroyed + "-delete"
	var reclaimErr error
	if c.mode == hwReal && c.claim && c.passed[claimMade] {
		reclaimErr = c.reclaimClaim(ctx, claimDelete)
	}
	if c.versionUpgradeEnabled() {
		c.record(ctx, HardwareVersionUpgradeStep, []string{nodeLocalStep}, func() error {
			return c.upgradeAfterClaim(ctx, reclaimErr)
		})
	}
	c.step(ctx, workerDestroy, nil, tfAction{operation: tfDestroy})
	if c.claim {
		c.verify(ctx, claimDestroyed, []string{claimMade, workerDestroy}, func() (string, error) {
			if reclaimErr != nil {
				return "", reclaimErr
			}
			detail, err := claimWentFirst(stepLogs(c.runner.dir, claimDelete) + stepLogs(c.runner.dir, workerDestroy))
			if err == nil && c.mode == hwReal {
				detail += ". The provisioner reclaimed the volume"
			}
			return detail, err
		})
	}
	if c.mode == hwReal {
		c.verify(ctx, workerGone, []string{workerDestroy}, func() (string, error) {
			return "the landscape lists nothing named for this run", c.nothingLeft(ctx)
		})
	}
}

func (c *workerCluster) state() (tfjson.State, error) {
	var state tfjson.State
	raw, err := c.runner.output(c.dir, tfAction{operation: tfShow})
	if err == nil {
		err = json.Unmarshal(raw, &state)
	}
	return state, err
}

func stateResource(state tfjson.State, address string) *tfjson.StateResource {
	if state.Values == nil || state.Values.RootModule == nil {
		return nil
	}
	for _, r := range state.Values.RootModule.Resources {
		if r.Address == address {
			return r
		}
	}
	return nil
}

func made(state tfjson.State, address string) bool {
	r := stateResource(state, address)
	return r != nil && !r.Tainted
}

// checkClaimMade checks that a single apply created the cluster, claim, and
// pod. This tests whether the cluster credentials worked during that apply.
func (c *workerCluster) checkClaimMade() (string, error) {
	state, err := c.state()
	if err != nil {
		return "", err
	}
	log := stepLogs(c.runner.dir, workerApply)
	for _, address := range []string{resourceName("kubernetes_cluster") + ".this[0]", claimAddress, podAddress} {
		if !made(state, address) || !strings.Contains(log, address+": Creation complete") {
			return "", fail("the apply that created the cluster didn't create %s", address)
		}
	}
	return "the claim and the pod came from the apply that created the cluster", nil
}

func boundClaim(claim *tfjson.StateResource) (string, error) {
	if claim == nil {
		return "", errors.New("no claim in state")
	}
	raw, err := json.Marshal(claim.AttributeValues)
	if err != nil {
		return "", err
	}
	var values struct {
		Spec []struct {
			Volume string `json:"volume_name"`
			Class  string `json:"storage_class_name"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(raw, &values); err != nil {
		return "", err
	}
	if len(values.Spec) != 1 || values.Spec[0].Volume == "" || values.Spec[0].Class == "" {
		return "", fail("the claim isn't bound to a volume with a storage class: %+v", values.Spec)
	}
	return fmt.Sprintf("bound to %s through class %s", values.Spec[0].Volume, values.Spec[0].Class), nil
}

func claimChecksHold(results []tfjson.CheckResultStatic) (string, error) {
	want := map[string]bool{claimCheck: true, podCheck: true}
	for _, result := range results {
		if result.Status == tfjson.CheckStatusPass {
			delete(want, result.Address.ToDisplay)
		}
	}
	if len(want) > 0 {
		return "", fail("%s didn't hold", strings.Join(slices.Sorted(maps.Keys(want)), " and "))
	}
	return "claim_bound and pod_running hold", nil
}

var clusterDestroying = regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(resourceName("kubernetes_cluster")) + `\.this\[0\]: Destroying\.\.\.`)

func claimWentFirst(log string) (string, error) {
	cluster := clusterDestroying.FindStringIndex(log)
	if cluster == nil {
		return "", errors.New("the destroy didn't delete the cluster")
	}
	for _, address := range []string{podAddress, claimAddress} {
		if gone := strings.Index(log, address+": Destruction complete"); gone < 0 || gone > cluster[0] {
			return "", fail("%s wasn't gone before the cluster's delete started", address)
		}
	}
	return "the pod and the claim were gone before the cluster's delete started", nil
}

// applyAndReplan checks the saved plan JSON on hardware. Terraform can exit 0
// even when the plan contains drift that would change state.
func (w walkthroughRun) applyAndReplan(ctx context.Context, step, dir string) error {
	r := w.runner
	if !w.hardware() {
		return r.applyAndReplan(ctx, step, dir)
	}
	if err := w.apply(ctx, step+applyStepSuffix, dir); err != nil {
		return err
	}
	const file = "replan.tfplan"
	defer os.Remove(filepath.Join(dir, file))
	if err := w.cleanPlan(ctx, step+replanStepSuffix, dir, file); err != nil || step != fullEverything {
		return err
	}
	return w.proveFullWalkthrough(ctx, dir, file)
}

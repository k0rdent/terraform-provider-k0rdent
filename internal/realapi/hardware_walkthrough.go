package realapi

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/quota"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

func (w walkthroughRun) configureHardwareBaseline(dir string, f *walkthrough.Tfvars) error {
	host := w.hw.hostPool
	if w.mode == hwFake {
		f.Values["cluster_type"] = w.hw.fakeBaselineType()
		host = "control-plane"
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

func (hw *hwRun) quotaOrganization(ctx context.Context, api *k0rdent.ClientWithResponses) (string, error) {
	if org := cmp.Or(os.Getenv("REAL_API_ORGANIZATION_ID"), os.Getenv("REAL_API_ORGANIZATION")); org != "" {
		return org, nil
	}
	projects, err := listAll(ctx, "projects", func(ctx context.Context, offset int) (*http.Response, error) {
		off, limit, err := pageOf(offset)
		if err != nil {
			return nil, err
		}
		return api.ListProjects(ctx, &k0rdent.ListProjectsParams{Offset: off, Limit: limit})
	})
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
	org, err := hw.quotaOrganization(ctx, api)
	if err != nil {
		return 0, err
	}
	headroom, err := ProjectNodeHeadroom(ctx, api, org, hw.project)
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
	if !hw.on("cluster") && !hw.on("instance_group") {
		hw.layout.Skip = "cluster build is off"
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	ct, err := api.GetClusterTypeWithResponse(ctx, hw.region, hw.clusterType, nil)
	if err != nil || ct.JSON200 == nil {
		return fail("could not read the pool layout for cluster type %s", hw.clusterType)
	}
	budget, err := hw.nodeBudget(ctx, api)
	if err != nil {
		return err
	}
	return hw.planWalkthrough(ct.JSON200.NodePools, budget)
}

func (hw *hwRun) planWalkthrough(pools []k0rdent.ClusterTypeNodePool, budget int64) error {
	pools = sortedPools(pools)
	hw.noWorkerPool = !slices.ContainsFunc(pools, func(p k0rdent.ClusterTypeNodePool) bool {
		return p.Role == k0rdent.NodePoolRoleWorker
	})
	_, hw.hostPool = baselinePools(pools)
	hw.baselineFallback = baselineNeedsFallback(pools, hw.hostPool)
	hw.groupGrows = groupCanGrow(pools, hw.hostPool)
	hw.layout = PlanPoolWalkthrough(pools, hw.on("cluster"), hw.on("instance_group"), budget)
	if hw.layout.Baseline > budget {
		return fail("hardware walkthrough needs %d nodes, above the %d-node project budget", hw.layout.Baseline, budget)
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

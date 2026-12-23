package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"golang.org/x/mod/semver"
)

var fixedPoolScaleRC = regexp.MustCompile(`^-rc\.[1-9][0-9]*$`)

const emptyPoolScaleSummary = "Cannot scale a cluster pool up from zero"

func deployedAPIVersion(version string) string {
	v := "v" + strings.TrimPrefix(version, "v")
	// x/mod accepts v1 and v1.3 as shorthand, but neither identifies the deployed patch.
	if !semver.IsValid(v) || strings.Count(v, ".") < 2 {
		return ""
	}
	return v
}

// EmptyPoolScaleAffected guards unknown versions and builds that can omit a new worker pool.
func EmptyPoolScaleAffected(version string) bool {
	v := deployedAPIVersion(version)
	// Growing a pool from zero requires changes in both compute and the workflow worker.
	if semver.Canonical(v) == "v1.4.0-dev" || strings.HasPrefix(v, "v1.4.0-dev.") {
		return semver.Compare(v, "v1.4.0-dev.10") < 0
	}
	// On the 1.3 line the platform fix for growing an empty pool first shipped in v1.3.2-rc.1.
	if core, _, _ := strings.Cut(semver.Canonical(v), "-"); core == "v1.3.2" {
		pre := semver.Prerelease(v)
		return pre != "" && !fixedPoolScaleRC.MatchString(pre)
	}
	return v == "" || (semver.MajorMinor(v) == "v1.3" && semver.Compare(v, "v1.3.2-rc.1") < 0)
}

func (r *clusterResource) guardsEmptyPoolScale() bool {
	return r.meta != nil && EmptyPoolScaleAffected(r.meta.apiVersion)
}

func (r *clusterResource) warnEmptyPoolScale(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if !r.guardsEmptyPoolScale() || resp.Diagnostics.HasError() || len(resp.RequiresReplace) != 0 {
		return
	}
	var prior, planned types.Map
	root := path.Root(nameNodePool)
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, root, &prior)...)
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, root, &planned)...)
	if resp.Diagnostics.HasError() {
		return
	}
	want, wantDiags := clusterPoolsFromModel(ctx, planned)
	have, haveDiags := clusterPoolsFromModel(ctx, prior)
	resp.Diagnostics.Append(wantDiags...)
	resp.Diagnostics.Append(haveDiags...)
	pools := emptyPoolsGrowing(want, have)
	if len(pools) == 0 || resp.Diagnostics.HasError() {
		return
	}
	// The framework reports attribute replacements after ModifyPlan.
	// A replacement never scales the existing cluster.
	if changes, known := plannedReplacements(ctx, req, resp); !known || len(changes) != 0 {
		return
	}
	for _, pool := range pools {
		if _, recorded := have[pool]; !recorded {
			resp.Diagnostics.AddAttributeWarning(root.AtMapKey(pool), "Apply checks the live pool count", r.unrecordedPoolAdvice(pool))
			continue
		}
		resp.Diagnostics.AddAttributeWarning(root.AtMapKey(pool), emptyPoolScaleSummary,
			r.emptyPoolScaleAdvice(pool)+" Apply checks the live count. If the platform reports zero or omits the pool, apply stops before changing the cluster.")
	}
}

func emptyPoolsGrowing(want, have map[string]int) []string {
	var blocked []string
	for _, pool := range sortedKeys(want) {
		// An omitted pool has no confirmed nodes, even after a settled read.
		if want[pool] > 0 && have[pool] <= 0 {
			blocked = append(blocked, pool)
		}
	}
	return blocked
}

func (r *clusterResource) unrecordedPoolAdvice(pool string) string {
	advice := fmt.Sprintf("State has no count for pool %q. Apply needs to confirm a positive node count before changing this pool. If the platform reports zero or omits the pool, apply stops before changing the cluster.", pool)
	if deployedAPIVersion(r.meta.apiVersion) == "" {
		return "Set api_version or K0RDENT_API_VERSION to the full deployed API version. " + advice
	}
	return advice
}

func (r *clusterResource) emptyPoolScaleAdvice(pool string) string {
	advice := fmt.Sprintf("The platform can't scale pool %q up when its last read reports zero. Set a positive "+
		"node count at create. For an existing pool whose last read reports zero, deliberately replace the "+
		"whole cluster with a positive node count for that pool. This destroys the cluster and its workloads.", pool)
	if deployedAPIVersion(r.meta.apiVersion) == "" {
		return "The API version is unknown. Set api_version on the provider, or K0RDENT_API_VERSION as its fallback, " +
			"to the full version supplied by your platform operator. If that version is affected, the following limits apply. " + advice
	}
	return advice
}

// A later read can lose a pool count after admission. Check the counts
// used to build the request before sending either half of a mixed resize.
func (r *clusterResource) blocksResize(want, have map[string]int, diags *diag.Diagnostics) bool {
	if !r.guardsEmptyPoolScale() {
		return false
	}
	return r.refusePoolGrowth(want, have, diags, "The provider stopped before sending the scale request.")
}

func (r *clusterResource) refusePoolGrowth(want, have map[string]int, diags *diag.Diagnostics, outcome string) bool {
	for _, pool := range emptyPoolsGrowing(want, have) {
		summary, detail := emptyPoolScaleSummary, r.emptyPoolScaleAdvice(pool)
		if _, ok := have[pool]; !ok {
			summary = "Cannot confirm the live pool count"
			detail = fmt.Sprintf("The platform omitted the count for pool %q. Ask the platform operator to confirm a positive node count, then run a fresh plan.", pool)
			if deployedAPIVersion(r.meta.apiVersion) == "" {
				detail += " Set api_version or K0RDENT_API_VERSION to the full deployed API version."
			}
		}
		diags.AddAttributeError(path.Root(nameNodePool).AtMapKey(pool), summary, detail+" "+outcome)
	}
	return diags.HasError()
}

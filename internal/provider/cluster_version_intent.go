package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// Pin records configured intent independently of the binding from the platform.
type clusterVersionIntent struct {
	Pin       string `json:"pin"`
	Drift     string `json:"drift,omitempty"`
	Uncertain bool   `json:"uncertain,omitempty"`
	Legacy    bool   `json:"legacy,omitempty"`
}

var clusterVersionIntentKey = privateKey[clusterVersionIntent]{"cluster_version_intent", "the cluster version intent"}

func (intent clusterVersionIntent) keeps(want, bound string) bool {
	return intent.Pin != "" && intent.Drift != "" &&
		clusterTypeRefEquivalent(intent.Pin, want) != refMismatch &&
		clusterTypeRefEquivalent(intent.Drift, bound) != refMismatch
}

func (intent clusterVersionIntent) isLegacyBinding(prior clusterModel, bound, held string) bool {
	if intent.Legacy {
		return sameClusterType(intent.Pin, bound)
	}
	// v0.1.0 stored the UID privately and could copy the live binding
	// into both fields. Only planning can see the declaration.
	storedPrivately := intent.Pin == "" && prior.UID.ValueString() == "" && held != ""
	if !storedPrivately {
		return false
	}
	copiedBinding := bound != "" && prior.ClusterType.ValueString() == bound && prior.ClusterTypeResolved.ValueString() == bound
	return copiedBinding
}

func (c clusterRefresh) refreshVersionIntent(ctx context.Context, state *clusterModel) {
	r, target, prior, req, resp := c.r, c.h.target, c.prior, c.req, c.resp
	intent, recorded := clusterVersionIntentKey.get(ctx, req.Private)
	bound := state.ClusterTypeResolved.ValueString()
	if intent.isLegacyBinding(prior, bound, heldUID(ctx, req.Private)) {
		if intent.Pin != bound {
			resp.Diagnostics.Append(clusterVersionIntentKey.set(ctx, resp.Private, clusterVersionIntent{Pin: bound, Legacy: true})...)
		}
		return
	}
	if !recorded {
		intent.Pin = prior.ClusterType.ValueString()
		previous := prior.ClusterTypeResolved.ValueString()
		intent.Uncertain = previous == "" || clusterTypeRefEquivalent(intent.Pin, previous) == refMismatch
	}
	if clusterTypeRefEquivalent(intent.Pin, bound) != refMismatch || !sameClusterType(intent.Pin, bound) {
		return
	}
	_, pinID := refTypeAndVersion(intent.Pin)
	typeID, boundID := refTypeAndVersion(bound)
	if pinID == "" || boundID == "" {
		return
	}

	if !intent.keeps(intent.Pin, bound) && !intent.Uncertain {
		later, known := r.versionIsLater(ctx, target.region, typeID, pinID, boundID)
		if known && !later {
			return
		}
		intent.Uncertain = !known
	}
	intent.Drift = bound
	state.ClusterType = types.StringValue(intent.Pin)
	resp.Diagnostics.Append(clusterVersionIntentKey.set(ctx, resp.Private, intent)...)
}

func (r *clusterResource) versionIsLater(ctx context.Context, region, typeID, pinID, boundID string) (later, known bool) {
	// A catalog lookup failure can't confer permission to submit an upgrade.
	var diags diag.Diagnostics
	versions, ok := listVersions(ctx, r.meta, region, typeID, nil, &diags)
	if !ok {
		return false, false
	}
	index := indexUpgradeVersions(versions)
	pin, havePin := index.Get(pinID)
	bound, haveBound := index.Get(boundID)
	return havePin && haveBound && *bound.Version > *pin.Version, havePin && haveBound
}

func (r *clusterResource) planClusterVersionIntent(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) clusterVersionIntent {
	intent, _ := clusterVersionIntentKey.get(ctx, req.Private)
	if !intent.Legacy {
		return intent
	}
	var configured, planned types.String
	var prior clusterModel
	attr := path.Root(nameClusterType)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, attr, &configured)...)
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, attr, &planned)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	want, bound := configured.ValueString(), prior.ClusterTypeResolved.ValueString()
	if resp.Diagnostics.HasError() || !configured.Equal(planned) || intent.Pin != bound || !sameClusterType(want, bound) {
		return intent
	}
	if clusterTypeRefEquivalent(want, bound) != refMismatch {
		intent = clusterVersionIntent{Pin: want}
		resp.Diagnostics.Append(clusterVersionIntentKey.set(ctx, resp.Private, intent)...)
		return intent
	}
	_, wantID := refTypeAndVersion(want)
	typeID, boundID := refTypeAndVersion(bound)
	if wantID == "" || boundID == "" {
		return intent
	}
	// The old declaration is unavailable. Recover the pin independently of
	// other edits once the catalog confirms that the live binding is later.
	if later, _ := r.versionIsLater(ctx, prior.Region.ValueString(), typeID, wantID, boundID); later {
		intent = clusterVersionIntent{Pin: want, Drift: bound}
		resp.Diagnostics.Append(clusterVersionIntentKey.set(ctx, resp.Private, intent)...)
	}
	return intent
}

func warnClusterVersionDrift(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, intent clusterVersionIntent) bool {
	if intent.Drift == "" {
		return false
	}
	var want, bound types.String
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(nameClusterType), &want)...)
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("cluster_type_resolved"), &bound)...)
	if !intent.keeps(want.ValueString(), bound.ValueString()) {
		return false
	}
	summary := "Cluster version advanced outside Terraform"
	detail := "Terraform will keep the observed binding."
	if intent.Uncertain {
		summary = "Cluster version intent is uncertain"
		detail = "Terraform will keep the observed binding until you explicitly change the version pin."
	}
	resp.Diagnostics.AddAttributeWarning(path.Root(nameClusterType), summary, redactDiagnosticText(
		fmt.Sprintf("The cluster reports %q and the configuration pins %q. %s", bound.ValueString(), want.ValueString(), detail)))
	return true
}

func rememberClusterVersionIntent(ctx context.Context, plan tfsdk.Plan, previous privateState, resp *resource.UpdateResponse) {
	if resp.Diagnostics.HasError() || resp.State.Raw.IsNull() {
		return
	}
	var want, bound types.String
	resp.Diagnostics.Append(plan.GetAttribute(ctx, path.Root(nameClusterType), &want)...)
	resp.Diagnostics.Append(resp.State.GetAttribute(ctx, path.Root("cluster_type_resolved"), &bound)...)
	intent, _ := clusterVersionIntentKey.get(ctx, previous)
	if want.ValueString() != "" && bound.ValueString() != "" &&
		clusterTypeRefEquivalent(want.ValueString(), bound.ValueString()) != refMismatch &&
		(intent.Pin != want.ValueString() || intent.Drift != "") {
		resp.Diagnostics.Append(clusterVersionIntentKey.set(ctx, resp.Private, clusterVersionIntent{Pin: want.ValueString()})...)
	}
}

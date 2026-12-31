package provider

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster/template"
)

type clusterTypeRefMatch int

const (
	refMismatch clusterTypeRefMatch = iota
	refIdentical
	refSameOrigin
	refVersionResolved
)

func clusterTypeRefEquivalent(configured, returned string) clusterTypeRefMatch {
	if configured == returned {
		return refIdentical
	}

	wantPath, wantOrigin := refPath(configured)
	gotPath, gotOrigin := refPath(returned)
	if wantPath == "" || gotPath == "" {
		return refMismatch
	}

	sameOrigin := wantOrigin == gotOrigin || wantOrigin == "" || gotOrigin == ""

	if wantPath == gotPath {
		switch {
		case wantOrigin == gotOrigin:
			return refIdentical
		case sameOrigin:
			return refSameOrigin
		default:
			return refMismatch
		}
	}

	// One direction only: a pin answered with the head has dropped the pin.
	if rest, ok := strings.CutPrefix(gotPath, wantPath+versionsSegment); ok && rest != "" && !strings.Contains(rest, "/") && sameOrigin {
		return refVersionResolved
	}

	return refMismatch
}

func clusterTypeRefReplacement() planmodifier.String {
	const desc = "replaced only when the new reference names a different ClusterType binding, " +
		"not merely a different spelling of the same one"
	return stringplanmodifier.RequiresReplaceIf(clusterTypeRefRequiresReplace, desc, desc)
}

func sameClusterType(a, b string) bool {
	pa, oa := refPath(a)
	pb, ob := refPath(b)
	baseA, _, _ := strings.Cut(pa, versionsSegment)
	baseB, _, _ := strings.Cut(pb, versionsSegment)
	return pa != "" && pb != "" && baseA == baseB && (oa == ob || oa == "" || ob == "")
}

func clusterTypeRefRequiresReplace(ctx context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return // create or destroy
	}
	resp.RequiresReplace = refNamesAnotherBinding(req.ConfigValue, req.StateValue, storedResolvedRef(ctx, req.State))
}

func refNamesAnotherBinding(configured, stored, resolved types.String) bool {
	if configured.IsNull() || configured.IsUnknown() || stored.IsNull() {
		return false
	}
	c, s := configured.ValueString(), stored.ValueString()
	if c == s || clusterTypeRefEquivalent(c, s) != refMismatch {
		return false
	}
	r := resolved.ValueString()
	return r == "" || clusterTypeRefEquivalent(c, r) == refMismatch
}

func storedResolvedRef(ctx context.Context, state tfsdk.State) types.String {
	var resolved types.String
	state.GetAttribute(ctx, path.Root("cluster_type_resolved"), &resolved)
	return resolved
}

func refPath(ref string) (path, origin string) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", ""
	}
	u, err := url.Parse(ref)
	if err != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", ""
	}
	path = strings.TrimSuffix(u.Path, "/")
	if path == "" {
		return "", ""
	}
	if u.Host == "" {
		return path, ""
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Host)
	switch scheme {
	case schemeHTTPS:
		host = strings.TrimSuffix(host, ":443")
	case "http":
		host = strings.TrimSuffix(host, ":80")
	}
	return path, scheme + "://" + host
}

func clusterTypeCreateRef(ref string) string {
	if p, ok := clusterTypeSentPath(ref); ok && p != ref {
		return p
	}
	return ref
}

var clusterTypeRefForm = stringCheck{
	described: described("must be a ClusterType reference, " + clusterTypeRefFormText),
	check: func(ref string) (string, string) {
		control := hasControlCharacter(ref)
		if p, parseable := clusterTypeSentPath(ref); parseable {
			control = control || hasControlCharacter(p)
			if _, ok := clusterTypeURIRegion(p); ok {
				return "", ""
			}
		}
		if control {
			return "ClusterType reference contains a control character",
				fmt.Sprintf("%q contains a control character. Remove it from the region, ClusterType id, or version. "+
					"Use the `self_link` of the `%s` data source.", ref, ResourceName(clusterTypeDataSourceSuffix))
		}
		return "Not a ClusterType reference",
			fmt.Sprintf("%q is not a ClusterType reference. A reference is %s. "+
				"Use the `self_link` of the `%s` data source, which has that form in the region it read.",
				ref, clusterTypeRefFormText, ResourceName(clusterTypeDataSourceSuffix))
	},
}

// Call after scope resolution: until then the plan's region can be null, which skips the check.
func refuseClusterTypeRegionMove(ctx context.Context, plan tfsdk.Plan, diags *diag.Diagnostics, kind string) {
	var clusterType, region types.String
	if plan.GetAttribute(ctx, path.Root(nameClusterType), &clusterType).HasError() ||
		plan.GetAttribute(ctx, path.Root(nameRegion), &region).HasError() {
		return
	}
	if clusterType.IsNull() || clusterType.IsUnknown() || region.IsNull() || region.IsUnknown() {
		return
	}
	p, _ := clusterTypeSentPath(clusterType.ValueString())
	uriRegion, ok := clusterTypeURIRegion(p)
	if !ok || uriRegion == region.ValueString() {
		return
	}
	diags.AddAttributeError(path.Root(nameClusterType), "The cluster type is in another region",
		fmt.Sprintf("`cluster_type` %q names the region %q, but this %s's region is %q. "+
			"The platform refuses a cluster type from another region, so the create would fail "+
			"after the plan approved it. Set `region` to %q, or use the `self_link` of the "+
			"`%s` data source read in %q. The plan was refused, so nothing was sent.\n\n"+refusedDestroyAdvice,
			clusterType.ValueString(), uriRegion, kind, region.ValueString(), uriRegion,
			ResourceName(clusterTypeDataSourceSuffix), region.ValueString()))
}

func refTypeAndVersion(ref string) (typeID, versionID string) {
	p, _ := refPath(ref)
	base, versionID, _ := strings.Cut(p, versionsSegment)
	return base[strings.LastIndex(base, "/")+1:], versionID
}

func importedClusterTypeRef(ctx context.Context, meta *Meta, region string, returned types.String) types.String {
	ref := returned.ValueString()
	typeID, versionID := refTypeAndVersion(ref)
	if meta == nil || meta.Client == nil || versionID == "" || typeID == "" {
		return returned
	}
	var ignored diag.Diagnostics
	versions, ok := listVersions(ctx, meta, region, typeID, nil, &ignored)
	if !ok {
		tflog.Debug(ctx, "kept the pinned cluster type on import: its versions weren't readable",
			map[string]any{nameClusterType: ref})
		return returned
	}
	if newestAvailable(versions) != versionID {
		return returned
	}
	head, _, _ := strings.Cut(ref, versionsSegment)
	return types.StringValue(head)
}

func newestAvailable(versions []k0rdent.ClusterTypeVersion) string {
	return cluster.VersionHistory(versions).LatestAvailableID()
}

type clusterTypeScope struct{ Client template.Reader }

func (m *Meta) clusterTypeScope() clusterTypeScope {
	return clusterTypeScope{Client: template.Reader{Wire: m.Client.ClientInterface}}
}

func listVersions(ctx context.Context, m *Meta, region, typeID string, params *k0rdent.ListClusterTypeVersionsParams, diags *diag.Diagnostics) ([]k0rdent.ClusterTypeVersion, bool) {
	page, err := m.clusterTypeScope().Client.ListClusterTypeVersions(ctx, region, typeID, params)
	if err != nil {
		addWaitError(diags, "Could not list the cluster type's versions", err)
		return nil, false
	}
	return page.Versions, true
}

func readHistoryVersion(ctx context.Context, m *Meta, region, clusterType string, version k0rdent.ClusterTypeVersion, diags *diag.Diagnostics) (template.ClusterType, bool) {
	reader := m.clusterTypeScope().Client
	got, err := reader.ReadHistorySnapshot(ctx, region, clusterType, version)
	return reportVersionRead(got, err, diags)
}

func readVersion(ctx context.Context, m *Meta, region, clusterType string, ref template.SnapshotRef, diags *diag.Diagnostics) (template.ClusterType, bool) {
	reader := m.clusterTypeScope().Client
	got, err := reader.ReadVersionSnapshot(ctx, region, clusterType, ref)
	return reportVersionRead(got, err, diags)
}

const versionReadMessage = "Could not read that version of the cluster type"

func reportVersionRead(got template.ClusterType, err error, diags *diag.Diagnostics) (template.ClusterType, bool) {
	if err != nil {
		addWaitError(diags, versionReadMessage, err)
		return template.ClusterType{}, false
	}
	return got, true
}

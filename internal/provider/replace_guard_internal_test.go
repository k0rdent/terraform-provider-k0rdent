package provider

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// The guard finds replacements by the framework's modifier type. A framework
// upgrade that renamed it would leave every resource unguarded and every other
// test green, so the name is pinned here for each kind this provider uses.
func TestReplacementModifiersAreRecognised(t *testing.T) {
	for name, m := range map[string]any{
		"string":    stringplanmodifier.RequiresReplace(),
		"string if": stringplanmodifier.RequiresReplaceIf(nil, "", ""),
		"int64":     int64planmodifier.RequiresReplace(),
		"bool":      boolplanmodifier.RequiresReplace(),
		"list":      listplanmodifier.RequiresReplace(),
		"set":       setplanmodifier.RequiresReplace(),
		"map":       mapplanmodifier.RequiresReplace(),
		"object":    objectplanmodifier.RequiresReplace(),
		"cluster":   clusterTypeRefReplacement(),
	} {
		if !IsReplacementModifier(m) {
			t.Errorf("%s: %T is not recognised as a replacement", name, m)
		}
	}
	for name, m := range map[string]any{
		"use state": stringplanmodifier.UseStateForUnknown(),
		"pkey":      recordPkey{},
		"nil":       nil,
	} {
		if IsReplacementModifier(m) {
			t.Errorf("%s: %T is taken for a replacement", name, m)
		}
	}
}

// tenantStateResources is every resource that holds tenant data, runs tenant
// workloads, or is the identity they authenticate as. The conformance matrix
// keeps its own copy, so that dropping one here does not also drop the check
// on it.
var tenantStateResources = map[string]func() resource.Resource{
	clusterResourceSuffix:       newClusterResource,
	instanceGroupResourceSuffix: newInstanceGroupResource,
	fileStoreResourceSuffix:     newFileStoreResource,
	subnetResourceSuffix:        newSubnetResource,
	networkResourceSuffix:       newNetworkResource,
	projectResourceSuffix:       newProjectResource,
}

func schemaOf(t *testing.T, r resource.Resource) schema.Schema {
	t.Helper()
	var resp resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("schema: %v", resp.Diagnostics)
	}
	return resp.Schema
}

// Which attributes replace which resource, written out. This is the table the
// generated documentation states, and a change to it is a change in what a
// configuration edit can destroy, so it should be a visible one.
func TestReplacingAttributesPerResource(t *testing.T) {
	want := map[string][]string{
		clusterResourceSuffix:           {"cluster_type", "id", "project", "region", "ssh_access"},
		instanceGroupResourceSuffix:     {"cluster_type", "id", "node_pool", "project", "region", "ssh_access"},
		fileStoreResourceSuffix:         {"id", "project", "region", "share_type"},
		subnetResourceSuffix:            {"address_pool", "allocate_gateway", "description", "display_name", "exclude_ranges", "id", "network", "prefix_length", "project", "region"},
		networkResourceSuffix:           {"evpn", "id", "infiniband", "nvlink", "project", "region"},
		projectResourceSuffix:           {"id", "organization_id", "region"},
		securityGroupResourceSuffix:     {"id", "project", "region"},
		vpcPeeringResourceSuffix:        {"description", "display_name", "id", "project", "region", "remote_vpc", "tags", "vpc"},
		vpcSecurityGroupsResourceSuffix: {"project", "region", "vpc"},
		// Never secret_wo: a new secret is a rotation of the same subscription.
		webhookSubscriptionResourceSuffix: {"event_types", "url"},
	}
	p := New("test")()
	for _, newResource := range p.Resources(context.Background()) {
		r := newResource()
		var meta resource.MetadataResponse
		r.Metadata(context.Background(), resource.MetadataRequest{ProviderTypeName: ProviderTypeName}, &meta)
		suffix := strings.TrimPrefix(meta.TypeName, ResourcePrefix())
		got := ReplacingAttributes(schemaOf(t, r))
		if !slices.Equal(got, want[suffix]) {
			t.Errorf("%s replaces on %q, want %q", suffix, got, want[suffix])
		}
	}
}

func TestProjectRecoveryTextNamesTheOriginalScope(t *testing.T) {
	text := schemaOf(t, &projectResource{}).MarkdownDescription
	checkProjectSchemaRecovery(t, text)
	checkProjectRecoveryAdvice(t, text)
	checkProjectRecoveryDocs(t)
}

func checkProjectSchemaRecovery(t *testing.T, text string) {
	for _, want := range []string{"old project's ID", "original organization", "original region"} {
		if !strings.Contains(text, want) {
			t.Errorf("project replacement text does not name %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Reusing the ID restores access to them") {
		t.Errorf("project replacement text promises access without the original region:\n%s", text)
	}
}

func checkProjectRecoveryAdvice(t *testing.T, text string) {
	for _, want := range []string{"original organization and region", "project created again with that id"} {
		if !strings.Contains(projectKeeps("old-project"), want) {
			t.Errorf("project recovery text does not contain %q: %s", want, projectKeeps("old-project"))
		}
	}
	for name, advice := range map[string]string{
		"project schema": text, "replacement guard": projectTenantState.loses, "delete warning": projectKeeps("old-project"),
	} {
		if !strings.Contains(advice, "legacy project") || !strings.Contains(advice, "own region") {
			t.Errorf("%s does not explain recovery for a legacy project's individually scoped holdings: %s", name, advice)
		}
	}
}

func checkProjectRecoveryDocs(t *testing.T) {
	for _, name := range []string{"../../docs/index.md", "../../docs/resources/project.md"} {
		page, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(page), "legacy project") || !strings.Contains(string(page), "own region") {
			t.Errorf("%s does not explain legacy recovery scope", name)
		}
	}
}

// Every tenant-state resource takes the opt-in, and nothing else does: an
// opt-in on a resource the guard does not cover would promise a refusal that
// never comes.
func TestOnlyTenantStateResourcesTakeTheOptIn(t *testing.T) {
	p := New("test")()
	for _, newResource := range p.Resources(context.Background()) {
		checkTenantOptIn(t, newResource())
	}
}

func checkTenantOptIn(t *testing.T, r resource.Resource) {
	t.Helper()
	var meta resource.MetadataResponse
	r.Metadata(context.Background(), resource.MetadataRequest{ProviderTypeName: ProviderTypeName}, &meta)
	suffix := strings.TrimPrefix(meta.TypeName, ResourcePrefix())
	s := schemaOf(t, r)
	a, has := s.Attributes[allowReplaceAttribute]
	_, tenant := tenantStateResources[suffix]
	switch {
	case tenant && !has:
		t.Errorf("%s holds tenant state and has no %s", suffix, allowReplaceAttribute)
	case !tenant && has:
		t.Errorf("%s holds no tenant state and has %s", suffix, allowReplaceAttribute)
	case has:
		if b, ok := a.(schema.BoolAttribute); !ok || !b.Optional || b.Computed || b.Default != nil {
			t.Errorf("%s.%s must be an optional bool with no default, so leaving it out keeps state null", suffix, allowReplaceAttribute)
		}
	}
	if tenant {
		if _, ok := r.(resource.ResourceWithModifyPlan); !ok {
			t.Errorf("%s has no ModifyPlan to run the guard from", suffix)
		}
		if !strings.Contains(s.MarkdownDescription, "`allow_replace = true`") {
			t.Errorf("%s's description does not say how to permit a replacement", suffix)
		}
	}
}

// replacedWithoutAsking is every registered resource that has an attribute
// whose change replaces it and isn't guarded, each with the reason. A new
// resource with a replacing attribute has to be guarded or named here, so
// leaving it unguarded is a decision someone wrote down rather than a step
// someone forgot.
var replacedWithoutAsking = map[string]string{
	securityGroupResourceSuffix:     "holds no tenant state: its rules are all in configuration",
	vpcPeeringResourceSuffix:        "holds no tenant state: it's a link between two VPCs",
	vpcSecurityGroupsResourceSuffix: "holds no tenant state: it's a binding of groups to a VPC",
	webhookSubscriptionResourceSuffix: "holds no tenant state: a replacement is a new subscription to " +
		"the same events",
}

// Every registered resource that a configuration edit can replace is either
// guarded, declaring `allow_replace`, or named in replacedWithoutAsking.
// A guarded resource is a tenant-state one, so this and
// TestOnlyTenantStateResourcesTakeTheOptIn together pin the whole list.
func TestEveryReplaceableResourceIsGuardedOrSaysWhy(t *testing.T) {
	seen := map[string]bool{}
	for _, newResource := range New("test")().Resources(context.Background()) {
		r := newResource()
		suffix := suffixOf(r)
		seen[suffix] = true
		replacing := ReplacingAttributes(schemaOf(t, r))
		_, guarded := schemaOf(t, r).Attributes[allowReplaceAttribute]
		why, exempt := replacedWithoutAsking[suffix]
		switch {
		case guarded && exempt:
			t.Errorf("%s is guarded and also listed as replaced without asking (%s)", suffix, why)
		case guarded:
			if _, tenant := tenantStateResources[suffix]; !tenant {
				t.Errorf("%s is guarded but isn't a tenant-state resource", suffix)
			}
		case len(replacing) > 0 && !exempt:
			t.Errorf("%s is replaced by a change to %q and isn't guarded. Guard it as "+
				"replace_guard_resource.go says, or add it to replacedWithoutAsking with the reason", suffix, replacing)
		case exempt && len(replacing) == 0:
			t.Errorf("%s is listed as replaced without asking, and nothing replaces it", suffix)
		}
	}
	for suffix := range replacedWithoutAsking {
		if !seen[suffix] {
			t.Errorf("%s is listed as replaced without asking and isn't registered", suffix)
		}
	}
}

func suffixOf(r resource.Resource) string {
	var meta resource.MetadataResponse
	r.Metadata(context.Background(), resource.MetadataRequest{ProviderTypeName: ProviderTypeName}, &meta)
	return strings.TrimPrefix(meta.TypeName, ResourcePrefix())
}

// The guard reaches top-level attributes and those inside a single nested
// object. A replacement modifier inside a list, set or map of objects would
// have a path per element, which it does not walk.
func TestNoReplacementTheGuardCannotReach(t *testing.T) {
	p := New("test")()
	for _, newResource := range p.Resources(context.Background()) {
		r := newResource()
		if got := unguardableReplacements(schemaOf(t, r)); len(got) > 0 {
			t.Errorf("%T: replacement modifiers the guard cannot reach: %q", r, got)
		}
	}
}

// unguardableReplacements lists replacement modifiers the guard cannot reach:
// ones inside a list, set or map of nested objects, whose paths depend on the
// elements. None exists today, and TestNoReplacementTheGuardCannotReach keeps it
// that way.
func unguardableReplacements(s schema.Schema) []string {
	var out []string
	var walk func(attrs map[string]schema.Attribute, parent string, inCollection bool)
	walk = func(attrs map[string]schema.Attribute, parent string, inCollection bool) {
		for name, a := range attrs {
			if inCollection && len(replacementModifiers(a)) > 0 {
				out = append(out, parent+name)
			}
			switch n := a.(type) {
			case schema.SingleNestedAttribute:
				walk(n.Attributes, parent+name+".", inCollection)
			case schema.ListNestedAttribute:
				walk(n.NestedObject.Attributes, parent+name+".", true)
			case schema.SetNestedAttribute:
				walk(n.NestedObject.Attributes, parent+name+".", true)
			case schema.MapNestedAttribute:
				walk(n.NestedObject.Attributes, parent+name+".", true)
			}
		}
	}
	walk(s.Attributes, "", false)
	slices.Sort(out)
	return out
}

// planOf runs a resource's ModifyPlan from prior to planned, with planned as
// the configuration too.
func planOf(t *testing.T, r resource.Resource, prior, planned map[string]tftypes.Value) resource.ModifyPlanResponse {
	t.Helper()
	stateRaw, s := testValue(t, r, prior)
	planRaw, _ := testValue(t, r, planned)
	resp := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}}
	modifier, ok := r.(resource.ResourceWithModifyPlan)
	if !ok {
		t.Fatalf("%T has no ModifyPlan", r)
	}
	modifier.ModifyPlan(context.Background(), resource.ModifyPlanRequest{
		Config: tfsdk.Config{Raw: planRaw, Schema: s.Schema},
		Plan:   tfsdk.Plan{Raw: planRaw, Schema: s.Schema},
		State:  tfsdk.State{Raw: stateRaw, Schema: s.Schema},
	}, &resp)
	return resp
}

func with(base map[string]tftypes.Value, changes map[string]tftypes.Value) map[string]tftypes.Value {
	out := make(map[string]tftypes.Value, len(base)+len(changes))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range changes {
		out[k] = v
	}
	return out
}

// The refusal and the opt-in, on each tenant-state resource, through the
// resource's own ModifyPlan. Every change here is one Terraform would make by
// replacement.
func TestTenantStateReplacementIsRefused(t *testing.T) {
	allow := tftypes.NewValue(tftypes.Bool, true)
	unknown := tftypes.NewValue(tftypes.Bool, tftypes.UnknownValue)
	subnet := map[string]tftypes.Value{
		"id": str("s1"), "network": str("n1"), "address_pool": str("/pool"),
		"prefix_length": tftypes.NewValue(tftypes.Number, 24), "display_name": str("a"),
	}
	for _, tc := range []struct {
		name      string
		r         resource.Resource
		prior     map[string]tftypes.Value
		change    map[string]tftypes.Value
		attribute string
	}{
		{"subnet display name", newSubnetResource(), subnet, map[string]tftypes.Value{"display_name": str("b")}, "display_name"},
		{"subnet prefix", newSubnetResource(), subnet, map[string]tftypes.Value{"prefix_length": tftypes.NewValue(tftypes.Number, 25)}, "prefix_length"},
		{"subnet network", newSubnetResource(), subnet, map[string]tftypes.Value{"network": str("n2")}, "network"},
		{"file store class", newFileStoreResource(), map[string]tftypes.Value{"id": str("f1"), "share_type": str("general"),
			"capacity_gib": tftypes.NewValue(tftypes.Number, 10)}, map[string]tftypes.Value{"share_type": str("high-speed")}, "share_type"},
		{"cluster id", newClusterResource(), clusterValues(verRef(1), verRef(1), 2, "active"), map[string]tftypes.Value{"id": str("c2")}, "id"},
		{"cluster type", newClusterResource(), clusterValues(verRef(1), verRef(1), 2, "active"),
			map[string]tftypes.Value{"cluster_type": str("/v1/regions/test/compute/cluster-types/cpu")}, "cluster_type"},
		{"project organization", newProjectResource(), map[string]tftypes.Value{"id": str("p1"), "organization_id": str("o1")},
			map[string]tftypes.Value{"organization_id": str("o2")}, "organization_id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refused := planOf(t, tc.r, tc.prior, with(tc.prior, tc.change))
			if got := errorSummaries(refused.Diagnostics); len(got) != 1 || !strings.Contains(got[0], "Changing `"+tc.attribute+"` would replace") {
				t.Fatalf("errors = %q, want one refusal naming %s", got, tc.attribute)
			}
			if d, ok := refused.Diagnostics.Errors()[0].(diag.DiagnosticWithPath); !ok || d.Path().String() != tc.attribute {
				t.Errorf("the refusal does not point at %s: %v", tc.attribute, refused.Diagnostics.Errors()[0])
			}

			permitted := planOf(t, tc.r, tc.prior, with(tc.prior, with(tc.change, map[string]tftypes.Value{allowReplaceAttribute: allow})))
			if permitted.Diagnostics.HasError() {
				t.Errorf("refused with the permission: %q", errorSummaries(permitted.Diagnostics))
			}

			// A value known only at apply cannot be shown to be true.
			pending := planOf(t, tc.r, tc.prior, with(tc.prior, with(tc.change, map[string]tftypes.Value{allowReplaceAttribute: unknown})))
			if !pending.Diagnostics.HasError() {
				t.Error("an unknown allow_replace let the replacement through")
			}
		})
	}
}

// The other half of 3.2: a change made in place is never refused, and the
// opt-in on its own plans nothing but itself.
func TestInPlaceChangesAreNotRefused(t *testing.T) {
	prior := clusterValues(verRef(1), verRef(1), 2, "active")
	for name, change := range map[string]map[string]tftypes.Value{
		"display name": {"display_name": str("renamed")},
		"scale":        {"node_pool": workersValue(3)},
		"a version":    {"cluster_type": str(verRef(4))},
		"the opt-in":   {allowReplaceAttribute: tftypes.NewValue(tftypes.Bool, true)},
	} {
		if got := planOf(t, newClusterResource(), prior, with(prior, change)); got.Diagnostics.HasError() {
			t.Errorf("%s: refused: %q", name, errorSummaries(got.Diagnostics))
		}
	}
}

// A moved region or project is decided in ModifyPlan rather than by a schema
// modifier, so the guard reads it from the response.
func TestAScopeMoveIsRefused(t *testing.T) {
	r := withMeta(&subnetResource{}, &Meta{Region: "test", Project: "test"})
	prior := map[string]tftypes.Value{"id": str("s1"), "network": str("n1"), "region": str("test"), "project": str("test")}
	resp := planOf(t, r, prior, with(prior, map[string]tftypes.Value{"project": str("elsewhere")}))
	if got := errorSummaries(resp.Diagnostics); len(got) != 1 || got[0] != "Changing `project` would replace this subnet" {
		t.Errorf("errors = %q", got)
	}
	if !slices.ContainsFunc(resp.RequiresReplace, path.Root("project").Equal) {
		t.Error("the move is no longer planned as a replacement")
	}
}

// Terraform plans a refresh before every destroy as if applying, and a
// refusal there stops the destroy. The refusal says how to destroy anyway.
func TestTheRefusalSaysHowToDestroyAnyway(t *testing.T) {
	const anyway = "\n\nIf you ran `terraform destroy`: Terraform plans a refresh before every destroy as if " +
		"applying, and this refusal stops that plan. Run `terraform destroy -refresh=false` to destroy " +
		"from state as it is."
	for name, refuse := range map[string]func(*diag.Diagnostics){
		"a replacement": func(d *diag.Diagnostics) {
			refuseReplacement(d, path.Root("ssh_access"), types.StringNull(), types.StringValue("x"), clusterTenantState)
		},
		"an empty binding": func(d *diag.Diagnostics) { refuseEmptyBinding(d, "v1") },
	} {
		var diags diag.Diagnostics
		refuse(&diags)
		if !diags.HasError() || !strings.HasSuffix(diags.Errors()[0].Detail(), anyway) {
			t.Errorf("%s: the refusal doesn't end saying how to destroy anyway:\n%v", name, diags)
		}
	}
}

// A plan modifier on a guarded resource reads the whole plan into the
// resource's model, `allow_replace` included, so it can decide from any of it.
func TestAGuardedPlanReadsIntoItsModel(t *testing.T) {
	ctx := context.Background()
	for suffix, read := range map[string]func(tfsdk.Plan) diag.Diagnostics{
		clusterResourceSuffix:       func(p tfsdk.Plan) diag.Diagnostics { var m clusterModel; return p.Get(ctx, &m) },
		instanceGroupResourceSuffix: func(p tfsdk.Plan) diag.Diagnostics { var m instanceGroupModel; return p.Get(ctx, &m) },
		fileStoreResourceSuffix:     func(p tfsdk.Plan) diag.Diagnostics { var m fileStoreModel; return p.Get(ctx, &m) },
		subnetResourceSuffix:        func(p tfsdk.Plan) diag.Diagnostics { var m subnetModel; return p.Get(ctx, &m) },
		networkResourceSuffix:       func(p tfsdk.Plan) diag.Diagnostics { var m networkModel; return p.Get(ctx, &m) },
		projectResourceSuffix:       func(p tfsdk.Plan) diag.Diagnostics { var m projectModel; return p.Get(ctx, &m) },
	} {
		newResource, ok := tenantStateResources[suffix]
		if !ok {
			t.Fatalf("%s isn't a tenant-state resource", suffix)
		}
		raw, s := testValue(t, newResource(), map[string]tftypes.Value{allowReplaceAttribute: yes})
		if d := read(tfsdk.Plan{Raw: raw, Schema: s.Schema}); d.HasError() {
			t.Errorf("%s: %v", suffix, d)
		}
	}
	if len(tenantStateResources) != 6 {
		t.Errorf("%d tenant-state resources, and this reads 6", len(tenantStateResources))
	}
}

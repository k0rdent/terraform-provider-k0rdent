package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	instanceGroupTenantState = tenantState{noun: "instance group", letsThrough: replacesOverState,
		loses: "An instance group's hosts run tenant workloads, and a replacement deprovisions " +
			"every host in it before new ones are provisioned."}
	fileStoreTenantState = tenantState{noun: "file store", letsThrough: replacesOverState,
		loses: "A file store holds tenant data, and a replacement deletes the store and the data " +
			"on it before an empty one is created."}
	subnetTenantState = tenantState{noun: nameSubnet, letsThrough: replacesOverState,
		loses: "A subnet holds the address allocation the workloads on it use. The API can't update a subnet. " +
			"A change deletes it and allocates another from the pool. The new subnet can have a different " +
			"CIDR or gateway."}
	networkTenantState = tenantState{noun: nameNetwork,
		loses: "A network carries the subnets and interfaces tenant workloads attach to, and a " +
			"replacement deletes it and allocates a new fabric segment."}
	projectTenantState = tenantState{noun: nameProject,
		loses: "A project contains the tenant's clusters, networks, subnets and API keys. A replacement " +
			"deletes it and creates another. Objects stay under the old project's ID and count against " +
			"quota. A different ID leaves them there. Reusing the ID in the original organization and " +
			"original region restores access to them. For a legacy project with no assigned region, recreate " +
			"it with that ID in the original organization and recover each holding in its own region."}
)

func replacementAllowed(ctx context.Context, config tfsdk.Config) bool {
	var allow types.Bool
	if d := config.GetAttribute(ctx, path.Root(allowReplaceAttribute), &allow); d.HasError() {
		return false
	}
	return allow.ValueBool()
}

func guardReplacement(ctx context.Context, what tenantState, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() || resp.Plan.Raw.IsNull() {
		return // a create or a destroy
	}
	if replacementAllowed(ctx, req.Config) {
		return
	}
	replacing, ok := plannedReplacements(ctx, req, resp)
	if !ok {
		resp.Diagnostics.AddError("The replacement guard could not read this resource's schema",
			fmt.Sprintf("The plan was refused because the provider cannot tell whether it replaces this %s.", what.noun))
		return
	}
	for _, r := range replacing {
		if what.letsThrough != nil && what.letsThrough(ctx, r.path, req.Private) {
			continue
		}
		refuseReplacement(&resp.Diagnostics, r.path, r.from, r.to, what)
	}
}

type plannedReplacement struct {
	path     path.Path
	from, to attr.Value
}

func plannedReplacements(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) (out []plannedReplacement, ok bool) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return nil, true
	}
	s, ok := req.Plan.Schema.(schema.Schema)
	if !ok {
		return nil, false
	}

	for _, p := range resp.RequiresReplace {
		var prior, planned attr.Value
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, p, &prior)...)
		resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, p, &planned)...)
		out = append(out, plannedReplacement{path: p, from: prior, to: planned})
	}

	in := probeInput{ctx: ctx, req: req, plan: resp.Plan}
	var walk func(attrs map[string]schema.Attribute, parent path.Path)
	walk = func(attrs map[string]schema.Attribute, parent path.Path) {
		for _, name := range sortedKeys(attrs) {
			p := parent.AtName(name)
			if from, to, replaces := in.replaces(attrs[name], p); replaces {
				out = append(out, plannedReplacement{path: p, from: from, to: to})
				continue
			}
			if nested, ok := attrs[name].(schema.SingleNestedAttribute); ok {
				walk(nested.Attributes, p)
			}
		}
	}
	walk(s.Attributes, path.Empty())
	return out, true
}

func refuseReplacement(diags *diag.Diagnostics, p path.Path, from, to attr.Value, what tenantState) {
	name := p.String()
	changed := fmt.Sprintf("`%s` goes from %s to %s.", name, describeValue(from), describeValue(to))
	if onlyReferencesUnknown(from, to) {
		changed = fmt.Sprintf("A configured SSH key, or a key reference, differs from the keys this "+
			"%s's nodes were made with.", what.noun)
	}
	diags.AddAttributeError(p,
		fmt.Sprintf("Changing `%s` would replace this %s", name, what.noun),
		fmt.Sprintf("%s That cannot be done in place, so Terraform would "+
			"destroy this %s and create another. %s\n\n"+
			"The plan is refused rather than making the replacement silently. To replace the %s "+
			"on purpose, add `%s = true` to this resource and plan again. To keep it, put `%s` back "+
			"to its current value.\n\n"+
			"%s",
			changed, what.noun, what.loses,
			what.noun, allowReplaceAttribute, name, destroyRefreshFalse))
}

const destroyRefreshFalse = "If you ran `terraform destroy`: Terraform plans a refresh before every destroy as if " +
	"applying, and this refusal stops that plan. Run `terraform destroy -refresh=false` to " +
	"destroy from state as it is."

func describeValue(v attr.Value) string {
	switch {
	case v == nil || v.IsNull():
		return "nothing"
	case v.IsUnknown():
		return "a value known only after apply"
	}
	return v.String()
}

type probeInput struct {
	ctx  context.Context
	req  resource.ModifyPlanRequest
	plan tfsdk.Plan
}

func values[V any](in probeInput, p path.Path, config, plan, state *V) bool {
	var diags diag.Diagnostics
	diags.Append(in.req.Config.GetAttribute(in.ctx, p, config)...)
	diags.Append(in.plan.GetAttribute(in.ctx, p, plan)...)
	diags.Append(in.req.State.GetAttribute(in.ctx, p, state)...)
	return !diags.HasError()
}

// Each modifier is asked again on the final plan: the framework's own answers are hidden and can be stale.
func (in probeInput) replaces(a schema.Attribute, p path.Path) (from, to attr.Value, replaces bool) {
	for _, m := range replacementModifiers(a) {
		if from, to, replaces = in.probe(m, p); replaces {
			return from, to, true
		}
	}
	return nil, nil, false
}

func (in probeInput) probe(m any, p path.Path) (from, to attr.Value, replaces bool) {
	r := in.req
	switch m := m.(type) {
	case planmodifier.String:
		return probeWith(in, p, func(c, pl, st types.String) bool {
			out := planmodifier.StringResponse{PlanValue: pl}
			m.PlanModifyString(in.ctx, planmodifier.StringRequest{Path: p, PathExpression: p.Expression(),
				Config: r.Config, ConfigValue: c, Plan: in.plan, PlanValue: pl, State: r.State, StateValue: st,
				Private: r.Private}, &out)
			return out.RequiresReplace
		})
	case planmodifier.Int64:
		return probeWith(in, p, func(c, pl, st types.Int64) bool {
			out := planmodifier.Int64Response{PlanValue: pl}
			m.PlanModifyInt64(in.ctx, planmodifier.Int64Request{Path: p, PathExpression: p.Expression(),
				Config: r.Config, ConfigValue: c, Plan: in.plan, PlanValue: pl, State: r.State, StateValue: st,
				Private: r.Private}, &out)
			return out.RequiresReplace
		})
	case planmodifier.Bool:
		return probeWith(in, p, func(c, pl, st types.Bool) bool {
			out := planmodifier.BoolResponse{PlanValue: pl}
			m.PlanModifyBool(in.ctx, planmodifier.BoolRequest{Path: p, PathExpression: p.Expression(),
				Config: r.Config, ConfigValue: c, Plan: in.plan, PlanValue: pl, State: r.State, StateValue: st,
				Private: r.Private}, &out)
			return out.RequiresReplace
		})
	case planmodifier.List:
		return probeWith(in, p, func(c, pl, st types.List) bool {
			out := planmodifier.ListResponse{PlanValue: pl}
			m.PlanModifyList(in.ctx, planmodifier.ListRequest{Path: p, PathExpression: p.Expression(),
				Config: r.Config, ConfigValue: c, Plan: in.plan, PlanValue: pl, State: r.State, StateValue: st,
				Private: r.Private}, &out)
			return out.RequiresReplace
		})
	case planmodifier.Set:
		return probeWith(in, p, func(c, pl, st types.Set) bool {
			out := planmodifier.SetResponse{PlanValue: pl}
			m.PlanModifySet(in.ctx, planmodifier.SetRequest{Path: p, PathExpression: p.Expression(),
				Config: r.Config, ConfigValue: c, Plan: in.plan, PlanValue: pl, State: r.State, StateValue: st,
				Private: r.Private}, &out)
			return out.RequiresReplace
		})
	case planmodifier.Map:
		return probeWith(in, p, func(c, pl, st types.Map) bool {
			out := planmodifier.MapResponse{PlanValue: pl}
			m.PlanModifyMap(in.ctx, planmodifier.MapRequest{Path: p, PathExpression: p.Expression(),
				Config: r.Config, ConfigValue: c, Plan: in.plan, PlanValue: pl, State: r.State, StateValue: st,
				Private: r.Private}, &out)
			return out.RequiresReplace
		})
	case planmodifier.Object:
		return probeWith(in, p, func(c, pl, st types.Object) bool {
			out := planmodifier.ObjectResponse{PlanValue: pl}
			m.PlanModifyObject(in.ctx, planmodifier.ObjectRequest{Path: p, PathExpression: p.Expression(),
				Config: r.Config, ConfigValue: c, Plan: in.plan, PlanValue: pl, State: r.State, StateValue: st,
				Private: r.Private}, &out)
			return out.RequiresReplace
		})
	}
	return nil, nil, false
}

func probeWith[V attr.Value](in probeInput, p path.Path, run func(config, plan, state V) bool) (from, to attr.Value, replaces bool) {
	var c, pl, st V
	if !values(in, p, &c, &pl, &st) || !run(c, pl, st) {
		return nil, nil, false
	}
	return st, pl, true
}

func onlyReferencesUnknown(from, to attr.Value) bool {
	f, okFrom := from.(types.Set)
	t, okTo := to.(types.Set)
	if !okFrom || !okTo || !hasKnownValue(f) || !hasKnownValue(t) {
		return from.Equal(to)
	}
	strip := func(s types.Set) (types.Set, bool) {
		var users []sshUserModel
		if s.ElementsAs(context.Background(), &users, false).HasError() {
			return s, false
		}
		for i := range users {
			users[i].Credentials = types.ListNull(types.StringType)
		}
		out, d := types.SetValueFrom(context.Background(), sshUserObjectType(), users)
		return out, !d.HasError()
	}
	fs, ok1 := strip(f)
	ts, ok2 := strip(t)
	return ok1 && ok2 && fs.Equal(ts)
}

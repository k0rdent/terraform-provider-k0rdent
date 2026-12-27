package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type objectFilter struct {
	tags        map[string]string
	displayName *regexp.Regexp
	state       string
}

type filterSubject struct {
	tags        map[string]string
	displayName *string
	state       string
}

func (f objectFilter) keeps(s filterSubject) bool {
	if !tagsMatch(f.tags, s.tags) {
		return false
	}
	if f.displayName != nil && (s.displayName == nil || !f.displayName.MatchString(*s.displayName)) {
		return false
	}
	return f.state == "" || s.state == f.state
}

func tagsMatch(want, have map[string]string) bool {
	for k, v := range want {
		if got, ok := have[k]; !ok || got != v {
			return false
		}
	}
	return true
}

func readObjectFilter(ctx context.Context, tags types.Map, displayNameRegex, state types.String) (objectFilter, diag.Diagnostics) {
	var f objectFilter
	var diags diag.Diagnostics
	if !tags.IsNull() && !tags.IsUnknown() {
		diags.Append(tags.ElementsAs(ctx, &f.tags, false)...)
	}
	if !displayNameRegex.IsNull() && !displayNameRegex.IsUnknown() {
		re, err := regexp.Compile(displayNameRegex.ValueString())
		if err != nil {
			diags.AddAttributeError(path.Root(nameDisplayNameRegex), "Not a regular expression", err.Error())
		}
		f.displayName = re
	}
	if !state.IsNull() && !state.IsUnknown() {
		f.state = state.ValueString()
	}
	return f, diags
}

// keptEntries projects the rows the filter keeps, in order, and stops at the
// first projection that fails. A filter that keeps nothing gives an empty
// list rather than null.
func keptEntries[R, E any](ctx context.Context, filter objectFilter, rows []R, subject func(R) filterSubject,
	entry func(context.Context, R) (E, diag.Diagnostics)) ([]E, diag.Diagnostics) {
	out := []E{}
	var diags diag.Diagnostics
	for _, row := range rows {
		if !filter.keeps(subject(row)) {
			continue
		}
		e, d := entry(ctx, row)
		diags.Append(d...)
		if diags.HasError() {
			return nil, diags
		}
		out = append(out, e)
	}
	return out, diags
}

var (
	networkStatesFilter       = enumStrings(k0rdent.NetworkEVPNStateValues()...)
	subnetStatesFilter        = enumStrings(k0rdent.SubnetStateValues()...)
	securityGroupStatesFilter = enumStrings(k0rdent.ListSecurityGroupsParamsStateValues()...)
	vpcStatesFilter           = enumStrings(k0rdent.VPCStateValues()...)
	peeringStatesFilter       = enumStrings(k0rdent.VPCPeeringStateValues()...)
	addressPoolStatesFilter   = enumStrings(k0rdent.AddressPoolStateValues()...)
	shareTypeStatesFilter     = enumStrings(k0rdent.ShareTypeStateValues()...)
	instanceStatesFilter      = enumStrings(k0rdent.ListInstancesParamsInStatesValues()...)
	projectStatusesFilter     = enumStrings(k0rdent.ListProjectsParamsStatusValues()...)
	clusterTypeStatusesFilter = enumStrings(k0rdent.ClusterTypeVersionStatusValues()...)
)

func enumStrings[T ~string](values ...T) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = string(v)
	}
	return out
}

func oneOfEnum[T ~string](values []T) validator.String {
	return stringvalidator.OneOf(enumStrings(values...)...)
}

func enumProse[T ~string](values []T) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = "`" + string(v) + "`"
	}
	if len(quoted) < 2 {
		return strings.Join(quoted, "")
	}
	return strings.Join(quoted[:len(quoted)-1], ", ") + " or " + quoted[len(quoted)-1]
}

func listedTagsAttribute() schema.MapAttribute {
	return computedStringMap("User-defined labels, as key-value pairs. Null when the object has none.")
}

const (
	filteredInProvider   = "Filtered in the provider, after the whole list is read: the list operation takes no such filter."
	descListFilterPrefix = "Return only the "
)

func tagsFilterAttribute(noun string) schema.MapAttribute {
	return schema.MapAttribute{
		Optional:    true,
		ElementType: types.StringType,
		MarkdownDescription: descListFilterPrefix + noun + " carrying every one of these tags with " +
			"exactly this value. Tags beyond these don't matter. " + filteredInProvider,
		Validators: []validator.Map{noNullTagValue{"every tag value must be set: a null value matches nothing"}},
	}
}

func displayNameRegexAttribute(noun string) schema.StringAttribute {
	return schema.StringAttribute{
		Optional: true,
		MarkdownDescription: descListFilterPrefix + noun + " whose `display_name` matches this " +
			"regular expression, in the RE2 syntax Terraform's own `regex` function takes. The " +
			"match isn't anchored, so `prod` finds `preprod-a`: write `^prod-` for a prefix. One " +
			"with no `display_name` never matches. " + filteredInProvider,
		Validators: []validator.String{validRegex},
	}
}

func stateFilterAttribute(noun, attr string, values []string, sentToPlatform bool) schema.StringAttribute {
	where := filteredInProvider
	if sentToPlatform {
		where = "Sent to the platform as the list operation's own filter, and checked again on " +
			"what comes back."
	}
	return schema.StringAttribute{
		Optional:            true,
		MarkdownDescription: descListFilterPrefix + noun + " whose `" + attr + "` is this value. " + where,
		Validators:          []validator.String{stringvalidator.OneOf(values...)},
	}
}

type noNullTagValue struct{ described }

func (noNullTagValue) ValidateMap(_ context.Context, req validator.MapRequest, resp *validator.MapResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	for k, v := range req.ConfigValue.Elements() {
		if v.IsNull() {
			resp.Diagnostics.AddAttributeError(req.Path.AtMapKey(k), "A tag filter value is null",
				fmt.Sprintf("Tag %q has no value. A filter matches a tag by its value, so give it one, "+
					"or leave the key out to match regardless of that tag.", k))
		}
	}
}

var validRegex = stringCheck{
	described: "must be a regular expression in RE2 syntax",
	check: func(raw string) (string, string) {
		if _, err := regexp.Compile(raw); err != nil {
			return "Not a regular expression",
				fmt.Sprintf("%q isn't a regular expression RE2 accepts: %v. RE2 is the syntax "+
					"Terraform's own `regex` function takes, and it has no lookaround or backreferences.", raw, err)
		}
		return "", ""
	},
}

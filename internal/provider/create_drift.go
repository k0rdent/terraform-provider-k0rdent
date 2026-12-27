package provider

import (
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// createDrift refuses to record an object a create without prior state would
// adopt, an object the platform already has under this configuration's create
// token, when the values it would record differ from the plan. Terraform
// taints a created row whose result differs from its plan, so the next plan
// would replace the object, deleting it. Terraform also rejects a create plan
// whose value differs from a known configured one, so the plan can't take the
// platform's values instead.
//
// An adopt-only plan always adopts, so it's refused at plan time. A plain
// create is refused when its apply adopts: Terraform plans a tainted row's
// replacement as a create with no prior state too, and that replacement
// deletes first, so it never adopts and mustn't be refused. A plain cluster
// plan that reads the token-matched cluster warns instead, naming the same
// values. Networks have no plan-time read, so only their apply refuses.
type createDrift struct {
	kind      string
	adoptOnly bool
	// planWarning warns at plan instead of refusing. The plan can't tell a
	// lost-state retry from a tainted row's replacement.
	planWarning bool
	// importID is set when the configuration derives the create token from
	// its values, so changing them can't make the create adopt the object.
	importID string
	// settable reports whether the configuration can set an attribute.
	settable func(name string) bool
}

func newCreateDrift(kind string, adoptOnly bool, plan tfsdk.Plan) createDrift {
	attributes := plan.Schema.GetAttributes()
	return createDrift{kind: kind, adoptOnly: adoptOnly, settable: func(name string) bool {
		a, ok := attributes[name]
		return !ok || a.IsRequired() || a.IsOptional()
	}}
}

const adoptCreateAdvice = "Without prior state this plan creates the row. Terraform taints a created row whose result " +
	"differs from its plan, so the next plan would replace the adopted cluster. Don't remove `adopt_only` or set it " +
	"to `false`: that plan's apply adopts the cluster too, and refuses it the same way. Nothing was sent: the plan " +
	"was refused."

const adoptedDriftAdvice = "This apply found the %[1]s already there, and its create token matches %[2]s. Recording " +
	"it would taint the row, since its values differ from the plan, and the next plan would replace the %[1]s. So " +
	"nothing was recorded, and the %[1]s wasn't changed."

const (
	planDriftIfCreate = "If this plan lists a create for the %[1]s, applying refuses to adopt it unless the " +
		"configuration matches."
	planDriftIfReplace = "If it lists a replace, applying deletes the %[1]s first, then creates it from this configuration."
	planDriftDerived   = "If this plan lists a create for the %[1]s, applying refuses to adopt it, though it carries " +
		"the create token this configuration derives."
)

const derivedDriftAdvice = " Changing the configuration changes that token, so the next create would fail instead. " +
	"Import the %[1]s with `terraform import <address> %[2]s`, then set the configuration to the platform's values."

// compare refuses each named attribute whose planned value got, the value
// the create would record, doesn't admit.
func (d createDrift) compare(diags *diag.Diagnostics, planned, got tftypes.Value, names []string) {
	var p, g map[string]tftypes.Value
	if planned.As(&p) != nil || got.As(&g) != nil {
		diags.AddError("The configuration couldn't be compared with the platform",
			"This is always a bug in the provider. Nothing was recorded.")
		return
	}
	refused := map[string]bool{}
	for _, name := range names {
		if admits(p[name], g[name]) {
			continue
		}
		// tags_all differs whenever tags does, and tags is the one to set.
		if name == tagsAllAttribute && refused["tags"] {
			continue
		}
		refused[name] = true
		d.attribute(diags, name, p[name], g[name])
	}
}

// compareAll compares every attribute but those the create records from the
// plan rather than from the platform.
func (d createDrift) compareAll(diags *diag.Diagnostics, planned, got tftypes.Value, fromPlan ...string) {
	var p map[string]tftypes.Value
	if planned.As(&p) != nil {
		d.compare(diags, planned, got, nil)
		return
	}
	names := slices.DeleteFunc(slices.Sorted(maps.Keys(p)), func(name string) bool { return slices.Contains(fromPlan, name) })
	d.compare(diags, planned, got, names)
}

func (d createDrift) attribute(diags *diag.Diagnostics, name string, planned, got tftypes.Value) {
	var pm, gm map[string]tftypes.Value
	// A map of objects, such as node_pool, is named key by key.
	mapType, isMap := planned.Type().(tftypes.Map)
	if isMap && mapType.ElementType.Is(tftypes.Object{}) && got.Type().Is(tftypes.Map{}) && planned.IsKnown() &&
		planned.As(&pm) == nil && got.As(&gm) == nil && pm != nil && gm != nil && sameKeys(pm, gm) {
		for _, key := range slices.Sorted(maps.Keys(pm)) {
			if admits(pm[key], gm[key]) {
				continue
			}
			d.refuse(diags, firstDifference(path.Root(name).AtMapKey(key), pm[key], gm[key]), name+"["+hclString(key)+"]",
				fmt.Sprintf("The platform has `%s = %s` in `%s`.", hclString(key), hclValue(gm[key]), name), setThat)
		}
		return
	}
	switch {
	case !d.settable(name) && name == tagsAllAttribute:
		d.refuse(diags, path.Root(name), name, fmt.Sprintf("The platform has `%s = %s`.", name, hclValue(got)),
			"Set `tags`, or the provider's `default_tags`, so they add up to that, and plan again.")
	case !d.settable(name):
		d.refuse(diags, path.Root(name), name, fmt.Sprintf("The platform has `%s = %s`, which the configuration doesn't set.",
			name, hclValue(got)), "")
	case got.IsNull():
		d.refuse(diags, path.Root(name), name, fmt.Sprintf("The platform has no `%s`.", name),
			fmt.Sprintf("Remove `%s` from the configuration and plan again.", name))
	default:
		d.refuse(diags, path.Root(name), name, fmt.Sprintf("The platform has `%s = %s`.", name, hclValue(got)), setThat)
	}
}

const setThat = "Set that in the configuration and plan again."

// refuse adds one attribute's refusal: what the platform has, how to change
// the configuration to match, and why. A derived token can't be matched by a
// configuration change alone, so its advice is an import instead. A plan
// warning says what each plan it can't tell apart does. Both CLIs fold
// warnings that share a summary, so its summary names the attribute.
func (d createDrift) refuse(diags *diag.Diagnostics, at path.Path, label, has, fix string) {
	summary, advice := "Configuration differs from the platform's "+d.kind,
		fmt.Sprintf(adoptedDriftAdvice, d.kind, "this configuration")
	if d.planWarning {
		ifCreate := fmt.Sprintf(planDriftIfCreate, d.kind)
		if d.importID != "" {
			ifCreate, fix = fmt.Sprintf(planDriftDerived, d.kind), strings.TrimSpace(fmt.Sprintf(derivedDriftAdvice, d.kind, d.importID))
		}
		diags.AddAttributeWarning(at, fmt.Sprintf("%s differs from the platform's %s", label, d.kind),
			redactDiagnosticText(strings.Join(slices.DeleteFunc([]string{
				has, ifCreate, fix, fmt.Sprintf(planDriftIfReplace, d.kind),
			}, func(s string) bool { return s == "" }), " ")))
		return
	}
	switch {
	case d.adoptOnly:
		summary, advice = "Adopt-only configuration differs from the platform", adoptCreateAdvice
	case d.importID != "":
		advice = fmt.Sprintf(adoptedDriftAdvice, d.kind, "the one this configuration derives") +
			fmt.Sprintf(derivedDriftAdvice, d.kind, d.importID)
		fix = ""
	}
	diags.AddAttributeError(at, summary, redactDiagnosticText(strings.Join(slices.DeleteFunc([]string{has, fix, advice},
		func(s string) bool { return s == "" }), " ")))
}

func sameKeys(a, b map[string]tftypes.Value) bool {
	return slices.Equal(slices.Sorted(maps.Keys(a)), slices.Sorted(maps.Keys(b)))
}

// firstDifference anchors an object's refusal at its first differing
// attribute, so the error points at that line of the configuration.
func firstDifference(at path.Path, planned, got tftypes.Value) path.Path {
	var p, g map[string]tftypes.Value
	if !planned.Type().Is(tftypes.Object{}) || planned.As(&p) != nil || got.As(&g) != nil {
		return at
	}
	for _, name := range slices.Sorted(maps.Keys(p)) {
		if !admits(p[name], g[name]) {
			return at.AtName(name)
		}
	}
	return at
}

// admits reports whether Terraform accepts got as the applied result of planned.
func admits(planned, got tftypes.Value) bool {
	switch {
	case !planned.IsKnown():
		return true
	case planned.IsFullyKnown():
		return planned.Equal(got)
	case got.IsNull() || !got.IsKnown():
		return false
	}
	var pl, gl []tftypes.Value
	if planned.As(&pl) == nil && got.As(&gl) == nil {
		if planned.Type().Is(tftypes.Set{}) {
			return admitsSet(pl, gl)
		}
		return admitsList(pl, gl)
	}
	return admitsMap(planned, got)
}

func admitsSet(planned, got []tftypes.Value) bool {
	if len(planned) != len(got) {
		return false
	}
	for _, p := range planned {
		if !slices.ContainsFunc(got, func(g tftypes.Value) bool { return admits(p, g) }) {
			return false
		}
	}
	return true
}

func admitsList(planned, got []tftypes.Value) bool {
	if len(planned) != len(got) {
		return false
	}
	for i, p := range planned {
		if !admits(p, got[i]) {
			return false
		}
	}
	return true
}

func admitsMap(planned, got tftypes.Value) bool {
	var pm, gm map[string]tftypes.Value
	if planned.As(&pm) != nil || got.As(&gm) != nil || len(pm) != len(gm) {
		return false
	}
	for k, p := range pm {
		if g, ok := gm[k]; !ok || !admits(p, g) {
			return false
		}
	}
	return true
}

// hclValue renders a value the way a configuration writes it. It leaves out
// an object's null attributes, since leaving one out sets it null, and it
// quotes every map key.
func hclValue(v tftypes.Value) string {
	if !v.IsKnown() || v.IsNull() {
		return "null"
	}
	var s string
	var n big.Float
	var b bool
	switch {
	case v.Type().Is(tftypes.String) && v.As(&s) == nil:
		return hclString(s)
	case v.Type().Is(tftypes.Number) && v.As(&n) == nil:
		return n.Text('f', -1)
	case v.Type().Is(tftypes.Bool) && v.As(&b) == nil:
		return strconv.FormatBool(b)
	}
	var list []tftypes.Value
	if v.As(&list) == nil {
		parts := make([]string, len(list))
		for i, e := range list {
			parts[i] = hclValue(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	var m map[string]tftypes.Value
	if v.As(&m) != nil {
		return v.String()
	}
	return hclMapping(m, v.Type().Is(tftypes.Object{}))
}

func hclMapping(m map[string]tftypes.Value, object bool) string {
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		switch {
		case object && m[k].IsNull():
		case object:
			parts = append(parts, k+" = "+hclValue(m[k]))
		default:
			parts = append(parts, hclString(k)+" = "+hclValue(m[k]))
		}
	}
	if len(parts) == 0 {
		return "{}"
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

// hclString quotes s as an HCL string literal, escaping template sequences
// so it reads back as the same text.
func hclString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case (r == '$' || r == '%') && strings.HasPrefix(s[i+1:], "{"):
			b.WriteRune(r)
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

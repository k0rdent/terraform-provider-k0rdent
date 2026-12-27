package provider

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	aschema "github.com/hashicorp/terraform-plugin-framework/action/schema"
	dschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	eschema "github.com/hashicorp/terraform-plugin-framework/ephemeral/schema"
	lschema "github.com/hashicorp/terraform-plugin-framework/list/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/defaults"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
)

const (
	forcesReplacementMarker   = "**Forces replacement**"
	canForceReplacementMarker = "**Can force replacement**"

	// RequiresReplaceIf uses its own description. RequiresReplace uses this one.
	requiresReplaceDescription    = "If the value of this attribute changes, Terraform will destroy and recreate the resource."
	descOperationTimeoutSetSuffix = "` sets it."
)

// ModifyPlan handles replacement of top-level region and project (scope.go).
type scopeRole int

const (
	notScope scopeRole = iota
	scopeReplaces
	regionInProject
)

func scopeOf(attrs reflect.Value, path string, resource bool) scopeRole {
	switch {
	case !resource || (path != nameRegion && path != nameProject):
		return notScope
	case path == nameRegion && attrs.MapIndex(reflect.ValueOf(nameProject)).IsValid():
		return regionInProject
	default:
		return scopeReplaces
	}
}

// Framework maps hold struct values in interfaces. Updating a description needs a copy.
func walkSchema(m reflect.Value, prefix string, visit func(string, reflect.Value) reflect.Value) {
	if !m.IsValid() {
		return
	}
	for it := m.MapRange(); it.Next(); {
		v := concrete(it.Value())
		if !v.IsValid() {
			continue
		}
		path := prefix + it.Key().String()
		if edited := visit(path, v); edited.IsValid() {
			m.SetMapIndex(it.Key(), edited)
		}
		for _, nested := range nestedMaps(v) {
			walkSchema(nested, path+".", visit)
		}
	}
}

func concrete(v reflect.Value) reflect.Value {
	for v.IsValid() && (v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer) {
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return reflect.Value{}
	}
	return v
}

func nestedMaps(v reflect.Value) []reflect.Value {
	var out []reflect.Value
	for _, holder := range []reflect.Value{v, v.FieldByName("NestedObject")} {
		if !holder.IsValid() {
			continue
		}
		for _, name := range []string{"Attributes", "Blocks"} {
			if m := holder.FieldByName(name); m.IsValid() {
				out = append(out, m)
			}
		}
	}
	return out
}

func listField(v reflect.Value, name string) []any {
	if !v.IsValid() {
		return nil
	}
	f := v.FieldByName(name)
	if !f.IsValid() {
		return nil
	}
	out := make([]any, f.Len())
	for i := range out {
		out[i] = f.Index(i).Interface()
	}
	return out
}

type describer interface {
	MarkdownDescription(context.Context) string
}

func validatorDescriptions(ctx context.Context, v reflect.Value) []string {
	var out []string
	for _, val := range listField(v, "Validators") {
		if d, ok := val.(describer); ok {
			if text := strings.TrimSpace(d.MarkdownDescription(ctx)); text != "" {
				out = append(out, text)
			}
		}
	}
	return out
}

// The framework's description doesn't give the default as a Terraform literal.
func defaultValue(ctx context.Context, v reflect.Value) (string, bool) {
	f := v.FieldByName("Default")
	if !f.IsValid() || f.IsNil() {
		return "", false
	}
	switch d := f.Interface().(type) {
	case defaults.String:
		var r defaults.StringResponse
		d.DefaultString(ctx, defaults.StringRequest{}, &r)
		return "`" + r.PlanValue.ValueString() + "`", true
	case defaults.Bool:
		var r defaults.BoolResponse
		d.DefaultBool(ctx, defaults.BoolRequest{}, &r)
		return "`" + strconv.FormatBool(r.PlanValue.ValueBool()) + "`", true
	case defaults.Int64:
		var r defaults.Int64Response
		d.DefaultInt64(ctx, defaults.Int64Request{}, &r)
		return "`" + strconv.FormatInt(r.PlanValue.ValueInt64(), 10) + "`", true
	case defaults.Float64:
		var r defaults.Float64Response
		d.DefaultFloat64(ctx, defaults.Float64Request{}, &r)
		return "`" + strconv.FormatFloat(r.PlanValue.ValueFloat64(), 'g', -1, 64) + "`", true
	case describer:
		return strings.TrimSuffix(strings.TrimSpace(d.MarkdownDescription(ctx)), "."), true
	}
	return "", false
}

type factWriter struct {
	kind    string
	guarded bool
}

func documentResourceSchema(s *schema.Schema) {
	_, guarded := s.Attributes[allowReplaceAttribute]
	factWriter{kind: nameResource, guarded: guarded}.document(s.Attributes, s.Blocks)
}

func documentDataSourceSchema(s *dschema.Schema) {
	factWriter{}.document(s.Attributes, s.Blocks)
}

func documentListSchema(s *lschema.Schema) {
	factWriter{}.document(s.Attributes, s.Blocks)
}

func documentEphemeralSchema(s *eschema.Schema) {
	factWriter{kind: "ephemeral resource"}.document(s.Attributes, s.Blocks)
}

func documentActionSchema(s *aschema.Schema) {
	factWriter{kind: nameAction}.document(s.Attributes, s.Blocks)
}

func (w factWriter) document(attributes, blocks any) {
	attrs, blks := reflect.ValueOf(attributes), reflect.ValueOf(blocks)
	if w.kind != "" {
		describeTimeouts(blks)
	}
	ctx := context.Background()
	walkSchema(attrs, "", func(path string, v reflect.Value) reflect.Value {
		return withFacts(v, w.facts(ctx, v, scopeOf(attrs, path, w.kind == nameResource)))
	})
	walkSchema(blks, "", func(_ string, v reflect.Value) reflect.Value {
		return withFacts(v, w.facts(ctx, v, notScope))
	})
}

func (w factWriter) facts(ctx context.Context, v reflect.Value, scope scopeRole) []string {
	var out []string
	if s := w.replacementSentence(ctx, v, scope); s != "" {
		out = append(out, s)
	}
	if def, ok := defaultValue(ctx, v); ok {
		out = append(out, "Defaults to "+def+".")
	}
	if limits := validatorDescriptions(ctx, v); len(limits) > 0 {
		for i, limit := range limits {
			r := []rune(limit)
			if unicode.IsLower(r[0]) {
				r[0] = unicode.ToUpper(r[0])
			}
			limits[i] = strings.TrimSuffix(string(r), ".") + "."
		}
		out = append(out, "**Constraints:** "+strings.Join(limits, " "))
	}
	a, ok := v.Interface().(interface {
		IsSensitive() bool
		IsWriteOnly() bool
	})
	if !ok {
		return out
	}
	if a.IsSensitive() {
		if w.kind == "ephemeral resource" {
			out = append(out, "**Sensitive:** Terraform hides it in output, and an ephemeral "+
				"resource's values are never written to plan or state.")
		} else {
			out = append(out, "**Sensitive:** Terraform hides it in plan and apply output, but "+
				"it's still written to state.")
		}
	}
	if a.IsWriteOnly() {
		out = append(out, "**Write-only:** Terraform sends it to the provider and never writes "+
			"it to plan or state.")
	}
	return out
}

func (w factWriter) replacementSentence(ctx context.Context, v reflect.Value, scope scopeRole) string {
	guard := ""
	if w.guarded {
		guard = " (needs `" + allowReplaceAttribute + " = true`)"
	}
	switch scope {
	case scopeReplaces:
		return forcesReplacementMarker + guard + "."
	case regionInProject:
		alone := "A change to `region` alone is refused"
		if w.guarded {
			alone += ", `" + allowReplaceAttribute + " = true` or not"
		}
		return canForceReplacementMarker + guard + ": when `project` changes with it, to a project in " +
			"the new region. " + alone + "."
	}
	when, mode := replacementCondition(ctx, v)
	switch mode {
	case replacesAlways:
		return forcesReplacementMarker + guard + "."
	case replacesSometimes:
		return canForceReplacementMarker + guard + ": " + when + "."
	default:
		return ""
	}
}

type replacementMode int

const (
	replacesNever replacementMode = iota
	replacesAlways
	replacesSometimes
)

func replacementCondition(ctx context.Context, v reflect.Value) (string, replacementMode) {
	var conditions []string
	for _, m := range listField(v, "PlanModifiers") {
		if !IsReplacementModifier(m) {
			continue
		}
		d := ""
		if dm, ok := m.(describer); ok {
			d = strings.TrimSpace(dm.MarkdownDescription(ctx))
		}
		if d == "" || d == requiresReplaceDescription {
			return "", replacesAlways
		}
		r := []rune(d)
		if len(r) > 1 && unicode.IsUpper(r[0]) && !unicode.IsUpper(r[1]) {
			r[0] = unicode.ToLower(r[0])
		}
		conditions = append(conditions, strings.TrimSuffix(string(r), "."))
	}
	if len(conditions) == 0 {
		return "", replacesNever
	}
	return strings.Join(conditions, ", and "), replacesSometimes
}

func withFacts(v reflect.Value, facts []string) reflect.Value {
	if len(facts) == 0 {
		return reflect.Value{}
	}
	field := "MarkdownDescription"
	if f := v.FieldByName(field); !f.IsValid() || f.String() == "" {
		field = "Description"
	}
	f := v.FieldByName(field)
	suffix := " " + strings.Join(facts, " ")
	// Don't substitute a list of facts for missing prose or append facts twice to shared maps.
	if !f.IsValid() || strings.TrimSpace(f.String()) == "" || strings.HasSuffix(f.String(), suffix) {
		return reflect.Value{}
	}
	out := reflect.New(v.Type()).Elem()
	out.Set(v)
	out.FieldByName(field).SetString(strings.TrimRight(f.String(), " ") + suffix)
	return out
}

var timeoutOperations = map[string]string{
	nameCreate: "Bounds the whole create, including the wait until the platform reports it ready.",
	"read":     "Bounds the whole read.",
	"update":   "Bounds the whole update, including the wait until the platform settles.",
	nameDelete: "Bounds the whole destroy, including the wait until the platform reports it gone.",
	"open":     "Bounds opening it, including the wait while the cluster is creating or updating.",
	"invoke":   "Bounds the whole invocation, including any wait until the platform settles.",
}

func timeoutBlock(blocks reflect.Value) reflect.Value {
	if !blocks.IsValid() {
		return reflect.Value{}
	}
	return concrete(blocks.MapIndex(reflect.ValueOf(nameTimeouts)))
}

func describeTimeouts(blocks reflect.Value) {
	block := timeoutBlock(blocks)
	if !block.IsValid() {
		return
	}
	attrs := block.FieldByName("Attributes")
	long := false
	for it := attrs.MapRange(); it.Next(); {
		if describeTimeout(it.Key().String(), attrs, it.Key(), concrete(it.Value())) {
			long = true
		}
	}
	which := "Each operation left out defaults"
	if long {
		which = "Left out, `create` and `delete` default to `" + shortDuration(DefaultLongOperationTimeout) +
			"` and every other operation"
	}
	out := reflect.New(block.Type()).Elem()
	out.Set(block)
	out.FieldByName("MarkdownDescription").SetString("How long each operation may take before it fails. " + which +
		" to the provider's `operation_timeout`, which is `" + shortDuration(DefaultOperationTimeout) +
		"` unless the provider block or `" + EnvVar(envOperationTimeout) + descOperationTimeoutSetSuffix)
	blocks.SetMapIndex(reflect.ValueOf(nameTimeouts), out)
}

func describeTimeout(name string, attrs, key, attr reflect.Value) bool {
	out := reflect.New(attr.Type()).Elem()
	out.Set(attr)
	field := out.FieldByName("MarkdownDescription")
	long := field.String() == longTimeoutMarker
	sentence := "Left out, it defaults to the provider's `operation_timeout`, which is `" +
		shortDuration(DefaultOperationTimeout) + "` unless the provider block or `" +
		EnvVar(envOperationTimeout) + descOperationTimeoutSetSuffix
	if long {
		sentence = longTimeoutDefaultSentence()
	}
	field.SetString(strings.TrimSpace(timeoutOperations[name] + " " + sentence))
	// The library accepts negative durations, which withTimeout would treat as the default.
	out.FieldByName("Validators").Set(reflect.ValueOf([]validator.String{positiveDuration}))
	attrs.SetMapIndex(key, out)
	return long
}

func longTimeoutDefaultSentence() string {
	return "Left out, it defaults to `" + shortDuration(DefaultLongOperationTimeout) +
		"`, or to the provider's `operation_timeout` once the provider block or `" +
		EnvVar(envOperationTimeout) + descOperationTimeoutSetSuffix
}

const longTimeoutMarker = "default: long"

// Building or freeing hardware can outlast the default operation timeout.
func hardwareTimeouts(ctx context.Context) schema.Block {
	block, ok := timeouts.Block(ctx, timeouts.Opts{Create: true, Update: true, Delete: true}).(schema.SingleNestedBlock)
	if !ok {
		panic("timeouts.Block is no longer a SingleNestedBlock")
	}
	for _, op := range []string{nameCreate, nameDelete} {
		a, ok := block.Attributes[op].(schema.StringAttribute)
		if !ok {
			panic("the " + op + " timeout is no longer a StringAttribute")
		}
		a.MarkdownDescription = longTimeoutMarker
		block.Attributes[op] = a
	}
	return block
}

// Use 30m rather than Go's 30m0s.
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

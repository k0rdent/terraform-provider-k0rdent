package provider

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"unicode"

	aschema "github.com/hashicorp/terraform-plugin-framework/action/schema"
	dschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	eschema "github.com/hashicorp/terraform-plugin-framework/ephemeral/schema"
	lschema "github.com/hashicorp/terraform-plugin-framework/list/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/defaults"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider/schemaprose"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider/schemawalk"
)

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
	diags   *diag.Diagnostics
}

func documentResourceSchema(s *schema.Schema, diags *diag.Diagnostics) {
	_, guarded := s.Attributes[allowReplaceAttribute]
	factWriter{diags: diags, kind: nameResource, guarded: guarded}.document(s.Attributes, s.Blocks)
}

func documentDataSourceSchema(s *dschema.Schema, diags *diag.Diagnostics) {
	factWriter{diags: diags}.document(s.Attributes, s.Blocks)
}

func documentListSchema(s *lschema.Schema, diags *diag.Diagnostics) {
	factWriter{diags: diags}.document(s.Attributes, s.Blocks)
}

func documentEphemeralSchema(s *eschema.Schema, diags *diag.Diagnostics) {
	factWriter{diags: diags, kind: "ephemeral resource"}.document(s.Attributes, s.Blocks)
}

func documentActionSchema(s *aschema.Schema, diags *diag.Diagnostics) {
	factWriter{diags: diags, kind: nameAction}.document(s.Attributes, s.Blocks)
}

func (w factWriter) document(attributes, blocks any) {
	attrs, blks := reflect.ValueOf(attributes), reflect.ValueOf(blocks)
	if w.kind != "" {
		describeTimeouts(blks, w.render)
	}
	ctx := context.Background()
	schemawalk.Walk(attrs, "", func(path string, v reflect.Value) reflect.Value {
		return withFacts(v, w.facts(ctx, v, scopeOf(attrs, path, w.kind == nameResource)))
	})
	schemawalk.Walk(blks, "", func(_ string, v reflect.Value) reflect.Value {
		return withFacts(v, w.facts(ctx, v, notScope))
	})
}

func (w factWriter) render(name string, data any) string {
	text, err := schemaprose.Render(name, data)
	if err != nil {
		w.diags.AddError("Cannot render schema description", err.Error())
	}
	return text
}

func (w factWriter) facts(ctx context.Context, v reflect.Value, scope scopeRole) []string {
	var out []string
	if s := w.replacementSentence(ctx, v, scope); s != "" {
		out = append(out, s)
	}
	if def, ok := defaultValue(ctx, v); ok {
		out = append(out, w.render("default", def))
	}
	if limits := validatorDescriptions(ctx, v); len(limits) > 0 {
		for i, limit := range limits {
			r := []rune(limit)
			if unicode.IsLower(r[0]) {
				r[0] = unicode.ToUpper(r[0])
			}
			limits[i] = strings.TrimSuffix(string(r), ".") + "."
		}
		out = append(out, w.render("constraints", strings.Join(limits, " ")))
	}
	a, ok := v.Interface().(interface {
		IsSensitive() bool
		IsWriteOnly() bool
	})
	if !ok {
		return out
	}
	if a.IsSensitive() {
		name := "sensitive"
		if w.kind == "ephemeral resource" {
			name = "ephemeral-sensitive"
		}
		out = append(out, w.render(name, nil))
	}
	if a.IsWriteOnly() {
		out = append(out, w.render("write-only", nil))
	}
	return out
}

func (w factWriter) replacementSentence(ctx context.Context, v reflect.Value, scope scopeRole) string {
	data := struct {
		Guarded                 bool
		AllowReplace, Condition string
	}{Guarded: w.guarded, AllowReplace: allowReplaceAttribute}
	switch scope {
	case scopeReplaces:
		return w.render("replace", data)
	case regionInProject:
		return w.render("region-in-project", data)
	}
	when, mode := replacementCondition(ctx, v)
	switch mode {
	case replacesAlways:
		return w.render("replace", data)
	case replacesSometimes:
		data.Condition = when
		return w.render("conditional-replace", data)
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

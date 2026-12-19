package provider

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
)

func allowReplaceSchemaAttribute(what tenantState) schema.BoolAttribute {
	return schema.BoolAttribute{
		Optional: true,
		MarkdownDescription: fmt.Sprintf("Permit a plan that replaces this %s. By default or with `false`, "+
			"the provider refuses a change that requires replacement. The plan names the attribute that would "+
			"force it. Set it to `true` alongside the change to permit replacement. Remove the setting afterwards "+
			"to restore the guard. To permit replacement, the value must be known when you plan. Setting or removing it on its own "+
			"changes Terraform state only.", what.noun),
	}
}

func declareReplacementGuard(s *schema.Schema, what tenantState, diags *diag.Diagnostics) {
	s.MarkdownDescription += replacementParagraph(*s, what)
	s.Attributes[allowReplaceAttribute] = allowReplaceSchemaAttribute(what)
	documentResourceSchema(s, diags)
}

func describeReplacement(s *schema.Schema, noun string, diags *diag.Diagnostics) {
	s.MarkdownDescription += replacementParagraph(*s, tenantState{noun: noun})
	documentResourceSchema(s, diags)
}

func replacementParagraph(s schema.Schema, what tenantState) string {
	var always, sometimes, conditions []string
	var needsProjectChange bool
	for _, name := range ReplacingAttributes(s) {
		when, conditional := "", false
		switch scopeOf(reflect.ValueOf(s.Attributes), name, true) {
		case regionInProject:
			needsProjectChange = true
			sometimes = append(sometimes, name)
			continue
		case notScope:
			var mode replacementMode
			when, mode = replacementCondition(context.Background(), reflect.ValueOf(attributeAt(s, name)))
			conditional = mode == replacesSometimes
		}
		if !conditional {
			always = append(always, name)
			continue
		}
		sometimes = append(sometimes, name)
		conditions = append(conditions, fmt.Sprintf("`%s`: %s.", name, when))
	}
	out := "\n\n**What replaces it.**"
	if len(always) > 0 {
		out += fmt.Sprintf(" Changing %s cannot be done in place and replaces the %s.", orList(always), what.noun)
	}
	if len(sometimes) > 0 {
		out += fmt.Sprintf(" Some changes to %s replace it too.", orList(sometimes))
		if len(conditions) > 0 {
			out += " " + strings.Join(conditions, " ")
		}
	}
	if needsProjectChange {
		out += " To change `region`, set `project` to a project in the new region. The provider rejects a known region mismatch at plan time. If it can't determine the project's region, the platform checks it at apply."
		if what.loses != "" {
			out += fmt.Sprintf(" `%s = true` doesn't change that.", allowReplaceAttribute)
		}
	}
	if what.loses == "" {
		return out + " Everything else changes in place."
	}
	return out + fmt.Sprintf(" %s So a plan that would replace it fails and names the attribute, "+
		"unless `%s = true` is set on the resource. Everything else changes in place.",
		what.loses, allowReplaceAttribute)
}

func orList(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = "`" + name + "`"
	}
	if n := len(quoted); n > 1 {
		return strings.Join(quoted[:n-1], ", ") + " or " + quoted[n-1]
	}
	return quoted[0]
}

func attributeAt(s schema.Schema, name string) schema.Attribute {
	parts := strings.Split(name, ".")
	a := s.Attributes[parts[0]]
	for _, p := range parts[1:] {
		nested, ok := a.(schema.SingleNestedAttribute)
		if !ok {
			return nil
		}
		a = nested.Attributes[p]
	}
	return a
}

func ReplacingAttributes(s schema.Schema) []string {
	var out []string
	for _, scope := range []string{nameRegion, nameProject} {
		if _, ok := s.Attributes[scope]; ok {
			out = append(out, scope)
		}
	}
	var walk func(attrs map[string]schema.Attribute, parent string)
	walk = func(attrs map[string]schema.Attribute, parent string) {
		for name, a := range attrs {
			if len(replacementModifiers(a)) > 0 {
				out = append(out, parent+name)
			}
			if nested, ok := a.(schema.SingleNestedAttribute); ok {
				walk(nested.Attributes, parent+name+".")
			}
		}
	}
	walk(s.Attributes, "")
	slices.Sort(out)
	return out
}

func replacementModifiers(a schema.Attribute) []any {
	return slices.DeleteFunc(listField(reflect.ValueOf(a), "PlanModifiers"), func(m any) bool { return !IsReplacementModifier(m) })
}

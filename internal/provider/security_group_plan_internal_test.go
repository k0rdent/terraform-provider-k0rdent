package provider

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestSecurityGroupCreatePlanWithLegacyReadback(t *testing.T) {
	t.Parallel()
	platform, run := resumableRun(t, "security group")
	platform.createState = "active"
	// This fixture reports both rule arrays and omits ruleCount.
	null := tftypes.NewValue(run.obj, nil)
	planned := run.plan(null, nil)
	want := map[string]tftypes.Value{
		"owner_kind": tftypes.NewValue(tftypes.String, nil),
		"rule_count": num(1),
	}
	created := run.apply(t.Context(), null, planned)
	if errs := diagnosticErrors(created.diags); len(errs) != 0 {
		t.Fatalf("create: %v", errs)
	}
	read, _ := run.read(created.state, created.private)
	for stage, state := range map[string]tftypes.Value{"plan": planned.state, "apply": created.state, "read": read} {
		for attr, value := range want {
			if got := recoveryValue(t, state, attr); !got.Equal(value) {
				t.Errorf("%s %s = %v, want %v", stage, attr, got, value)
			}
		}
	}
}

func TestCrossDirectionRuleNamesWarnOnlyForKnownOverlaps(t *testing.T) {
	ctx := t.Context()
	r := &securityGroupResource{}
	rules := func(direction string, names ...tftypes.Value) tftypes.Value {
		base := ruleList(t, r, direction, len(names))
		var values []tftypes.Value
		if err := base.As(&values); err != nil {
			t.Fatal(err)
		}
		for i, value := range values {
			var fields map[string]tftypes.Value
			if err := value.As(&fields); err != nil {
				t.Fatal(err)
			}
			fields["name"] = names[i]
			values[i] = tftypes.NewValue(value.Type(), fields)
		}
		return tftypes.NewValue(base.Type(), values)
	}

	raw, s := testValue(t, r, map[string]tftypes.Value{
		nameIngress: rules(nameIngress, str("zulu"), unknownString, str("alpha"), str("ingress-only")),
		nameEgress:  rules(nameEgress, str("zulu"), str("egress-only"), str("alpha"), unknownString),
	})
	resp := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Raw: raw, Schema: s.Schema}}
	warnCrossDirectionRuleNames(ctx, &resp)
	want := diag.Diagnostics{diag.NewAttributeWarningDiagnostic(path.Root(nameEgress), "Security group rule names overlap",
		`Both ingress and egress use these names: ["alpha" "zulu"]. NICo can fail to apply rules with shared names. Use distinct names across directions.`)}
	if !resp.Diagnostics.Equal(want) {
		t.Errorf("diagnostics = %v, want %v", resp.Diagnostics, want)
	}
}

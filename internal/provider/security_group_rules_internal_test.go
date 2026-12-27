package provider

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestSecurityGroupPlansWithNoRules(t *testing.T) {
	ctx := t.Context()
	r := withMeta(&securityGroupResource{}, &Meta{Region: "test", Project: "test"})
	raw, schema := testValue(t, r, nil)
	object, ok := raw.Type().(tftypes.Object)
	if !ok {
		t.Fatal("security group schema is not an object")
	}
	rulesType := object.AttributeTypes[nameIngress]
	raw, _ = testValue(t, r, map[string]tftypes.Value{
		nameIngress: tftypes.NewValue(rulesType, []tftypes.Value{}),
		nameEgress:  tftypes.NewValue(rulesType, []tftypes.Value{}),
	})
	req := resource.ModifyPlanRequest{
		Config: tfsdk.Config{Raw: raw, Schema: schema.Schema},
		Plan:   tfsdk.Plan{Raw: raw, Schema: schema.Schema},
		State:  tfsdk.State{Raw: tftypes.NewValue(raw.Type(), nil), Schema: schema.Schema},
	}
	resp := resource.ModifyPlanResponse{Plan: req.Plan}
	r.ModifyPlan(ctx, req, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("empty security group plan: %s", diagText(resp.Diagnostics))
	}
}

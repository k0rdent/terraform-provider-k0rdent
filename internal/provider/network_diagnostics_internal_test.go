package provider

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestNetworkDiagnostics(t *testing.T) {
	t.Run("duplicate-rule-name", func(t *testing.T) {
		r := withMeta(&securityGroupResource{}, &Meta{Region: "test", Project: "test"})
		raw, schema := testValue(t, r, nil)
		plan := tfsdk.Plan{Raw: raw, Schema: schema.Schema}
		rule := ruleModel{
			Name: types.StringValue("web"), Action: types.StringValue("permit"), Protocol: types.StringValue("tcp"),
			SourcePrefix: types.StringValue("192.0.2.0/24"), DestinationPrefix: types.StringValue("198.51.100.0/24"),
		}
		for _, direction := range []string{nameIngress, nameEgress} {
			if ds := plan.SetAttribute(t.Context(), path.Root(direction), []ruleModel{rule}); ds.HasError() {
				t.Fatal(ds)
			}
		}
		state := tfsdk.State{Raw: tftypes.NewValue(raw.Type(), nil), Schema: schema.Schema}
		req := resource.ModifyPlanRequest{Config: tfsdk.Config(plan), Plan: plan, State: state}
		resp := resource.ModifyPlanResponse{Plan: plan}
		r.ModifyPlan(t.Context(), req, &resp)
		checkNetworkWarning(t, resp.Diagnostics, "web", "ingress", "egress", "distinct")
		for _, direction := range []string{nameIngress, nameEgress} {
			var planned []ruleModel
			if ds := resp.Plan.GetAttribute(t.Context(), path.Root(direction), &planned); ds.HasError() {
				t.Fatal(ds)
			}
			if len(planned) != 1 || !planned[0].Name.Equal(rule.Name) {
				t.Errorf("%s rule names changed: %v", direction, planned)
			}
		}
	})
	t.Run("reported-peering-failure", func(t *testing.T) {
		checkPeeringRefreshDiagnostics(t)
	})
}

func checkNetworkWarning(t *testing.T, ds diag.Diagnostics, phrases ...string) {
	t.Helper()
	if ds.HasError() || ds.WarningsCount() != 1 {
		t.Errorf("want one warning, got %v", ds)
		return
	}
	warning := ds.Warnings()[0]
	for _, phrase := range phrases {
		if !strings.Contains(warning.Detail(), phrase) {
			t.Errorf("warning %q lacks %q", warning.Detail(), phrase)
		}
	}
}

func checkPeeringRefreshDiagnostics(t *testing.T) {
	t.Helper()
	const secret = "fixture-credential-hidden-from-warning"
	const reason = "fabric rejected route"
	k0rdent.RegisterDiagnosticSecret(secret)
	reported := "active"
	client := testHandlerClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			t.Errorf("refresh made an unexpected %s", req.Method)
		}
		body := peeringBody(reported)
		body["uid"] = identityHeld
		body["selfLink"] = req.URL.Path
		if reported == "failed" {
			body["stateMessage"] = reason + " " + secret + "\x1b"
		}
		writeJSON(w, body)
	}))
	meta := &Meta{Region: "test", Project: "elsewhere", Client: client}
	r := withMeta(&vpcPeeringResource{}, meta)
	plan, _ := peeringPlan(t, r, str("p1"))
	req := resource.ReadRequest{State: tfsdk.State(plan)}
	setHeldUID(t, &req.Private, identityHeld)
	input := map[string]tftypes.Value{"id": str("p1"), "vpc": str("near")}
	for _, reported = range []string{"active", "failed"} {
		resp := resource.ReadResponse{State: req.State, Private: req.Private}
		r.Read(t.Context(), req, &resp)
		data := readTestDataSource(t, &vpcPeeringDataSource{dataSourceBase: dataSourceBase{meta: meta}}, input)
		checkPeeringResult(t, resp.State, resp.Diagnostics, reported, reason, secret)
		checkPeeringResult(t, data.State, data.Diagnostics, reported, reason, secret)
		req.State = resp.State
	}
}

func checkPeeringResult(t *testing.T, observed tfsdk.State, ds diag.Diagnostics, reported, reason, secret string) {
	t.Helper()
	if state := stateAttr(t, observed, nameState); state != reported {
		t.Errorf("state = %q, want %q", state, reported)
	}
	if stateID(t, observed) != "p1" {
		t.Error("refresh changed the peering ID")
	}
	if reported == "active" {
		if len(ds) != 0 {
			t.Errorf("healthy peering emitted %v", ds)
		}
		return
	}
	checkNetworkWarning(t, ds, "p1", reason, "[REDACTED]")
	for _, warning := range ds.Warnings() {
		if strings.Contains(warning.Detail(), "\x1b") || strings.Contains(warning.Detail(), secret) {
			t.Error("peering warning included raw diagnostic text")
		}
	}
}

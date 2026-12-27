package provider

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestLegacyRowWithoutEitherUIDGivesReimportSteps(t *testing.T) {
	t.Run("delete", func(t *testing.T) {
		c := deleteUIDCaseNamed(t, "instance group")
		api := &deleteUIDAPI{t: t, c: c, answer: always(http.StatusAccepted),
			read: func(int, int) deleteView { return deleteView{uid: heldDeleteUID, state: "active"} }}
		server, schemas := deleteUIDServer(t, api.serve().URL, "3s")
		result, _ := applyProtocolDelete(t, server, schemas, ResourceName(c.suffix), map[string]string{
			"id": "object", "region": "us-texas-1", "project": "demo",
		}, nil)
		writes, _ := api.counts()
		checkMissingUIDAdvice(t, "us-texas-1/demo/<id>", writes, strings.Join(diagnosticErrors(result.Diagnostics), "\n"))
		if result.NewState == nil {
			t.Fatal("delete did not return the retained state")
		}
		state, err := result.NewState.Unmarshal(schemas.ResourceSchemas[ResourceName(c.suffix)].ValueType())
		if err != nil || state.IsNull() {
			t.Fatalf("delete removed the row: %v, %v", state, err)
		}
	})
	t.Run("scale", func(t *testing.T) {
		meta, writes := groupWithPreviousScaleFailure(t, false)
		r := withMeta(&instanceGroupResource{}, meta)
		values := func(size int64) map[string]tftypes.Value {
			return map[string]tftypes.Value{
				"id": str("g1"), "region": str("test"), "project": str("test"),
				"cluster_type": str(testPinnedRef), "state": str("active"),
				"node_pool": poolValue(t, r, map[string]int64{"workers": size}),
			}
		}
		before, schema := testValue(t, r, values(2))
		planned, _ := testValue(t, r, values(3))
		state := tfsdk.State{Raw: before, Schema: schema.Schema}
		req := resource.UpdateRequest{State: state, Plan: tfsdk.Plan{Raw: planned, Schema: schema.Schema}}
		freshPrivate(t, &req.Private, nil)
		resp := resource.UpdateResponse{State: state}
		r.Update(t.Context(), req, &resp)
		if !resp.Diagnostics.HasError() {
			t.Fatal("a scale without a held UID was accepted")
		}
		checkMissingUIDAdvice(t, "test/test/<id>", *writes, diagText(resp.Diagnostics))
		if !resp.State.Raw.Equal(before) {
			t.Fatalf("scale changed state without a UID: %v", resp.State.Raw)
		}
	})
}

func checkMissingUIDAdvice(t *testing.T, importID string, writes int, diagnostics string) {
	t.Helper()
	if writes != 0 || !strings.Contains(diagnostics, "state contains no UID") ||
		!hasReimportSteps(diagnostics, importID) {
		t.Fatalf("%d writes, diagnostic %q, want no write and the reimport steps", writes, diagnostics)
	}
}

func hasReimportSteps(diagnostic, importID string) bool {
	show := strings.Index(diagnostic, "terraform state show <address>")
	remove := strings.Index(diagnostic, "terraform state rm <address>")
	load := strings.Index(diagnostic, "terraform import <address> "+importID)
	destroy := strings.Index(diagnostic, "terraform destroy")
	return show >= 0 && show < remove && remove < load && load < destroy
}

func TestScaleResendRequiresAStateUID(t *testing.T) {
	group := heldGroup{}
	if err := group.confirmScaleResend(t.Context(), 2, &groupScaleAttempt{}); err == nil {
		t.Fatal("authorised a scale resend without a UID from state")
	}
}

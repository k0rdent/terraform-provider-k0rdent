package provider

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestPlanImportAdviceTransportError(t *testing.T) {
	for _, tc := range []planImportReadCase{
		{"network", "/networks/existing", func(meta *Meta) resource.ResourceWithModifyPlan {
			return withMeta(&networkResource{}, meta)
		}},
		{"subnet", "/networks/parent/subnets/existing", func(meta *Meta) resource.ResourceWithModifyPlan {
			return withMeta(&subnetResource{}, meta)
		}},
		{"security_group", "/security-groups/existing", func(meta *Meta) resource.ResourceWithModifyPlan {
			return withMeta(&securityGroupResource{}, meta)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkDroppedPlanImportRead(t, tc)
		})
	}
}

type planImportReadCase struct {
	name, pathSuffix string
	newResource      func(*Meta) resource.ResourceWithModifyPlan
}

func checkDroppedPlanImportRead(t *testing.T, tc planImportReadCase) {
	t.Helper()
	endpoint, dropped := newDroppedPlanImportRead(t, tc.pathSuffix)
	r := tc.newResource(testClusterMeta(t, endpoint, time.Minute))
	attrs := map[string]tftypes.Value{"id": str("existing"), "region": str("test"), "project": str("test")}
	if tc.name == "subnet" {
		attrs["network"] = str("parent")
	}
	if tc.name == "security_group" {
		attrs["ingress"] = ruleList(t, r, "ingress", 1)
	}
	planRaw, schema := testValue(t, r, attrs)
	plan := tfsdk.Plan{Raw: planRaw, Schema: schema.Schema}
	resp := resource.ModifyPlanResponse{Plan: plan}
	r.ModifyPlan(t.Context(), resource.ModifyPlanRequest{
		Config: tfsdk.Config{Raw: planRaw, Schema: schema.Schema}, Plan: plan,
		State: tfsdk.State{Raw: tftypes.NewValue(planRaw.Type(), nil), Schema: schema.Schema},
	}, &resp)
	if !dropped.Load() {
		t.Error("the plan did not make the GET that drops the connection")
	}
	if len(resp.Diagnostics) != 0 {
		t.Errorf("dropped GET produced plan diagnostics, want none:\n%s", diagText(resp.Diagnostics))
	}
	var id types.String
	if diags := resp.Plan.GetAttribute(t.Context(), path.Root("id"), &id); diags.HasError() || id.ValueString() != "existing" {
		t.Errorf("dropped GET left planned id %v with diagnostics %v, want existing", id, diags)
	}
}

func newDroppedPlanImportRead(t *testing.T, pathSuffix string) (string, *atomic.Bool) {
	t.Helper()
	var dropped atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && req.URL.Path == "/v1/regions/global/projects" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		// The list beside the name is dropped too, and is no reason for a diagnostic either.
		named := strings.HasSuffix(req.URL.Path, pathSuffix)
		if req.Method != http.MethodGet || !named && !strings.HasSuffix(req.URL.Path+"/existing", pathSuffix) {
			t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
			http.NotFound(w, req)
			return
		}
		dropped.CompareAndSwap(false, named)
		var err error
		dropConnection(w, &err)
		if err != nil {
			t.Errorf("drop the plan-time GET: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL, &dropped
}

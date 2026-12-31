package provider

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
)

const refusedTypeSummary = "The platform would refuse this cluster type"

// planNewCluster plans a cluster that isn't in state on the fake. exists puts
// a cluster under its id. It returns the plan and the requests it sent.
func planNewCluster(t *testing.T, ref string, exists bool) (resource.ModifyPlanResponse, []string) {
	t.Helper()
	api, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var sent []string
	transport := retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		if !strings.Contains(req.URL.Path, "/auth/") {
			sent = append(sent, req.Method+" "+req.URL.Path)
		}
		if exists && strings.HasSuffix(req.URL.Path, "/clusters/c1") {
			reply := httptest.NewRecorder()
			writeTestJSON(t, reply, http.StatusOK, map[string]any{"id": "c1", "uid": identityHeld, "state": "active", "clusterType": ref})
			return reply.Result(), nil
		}
		return api.RoundTrip(req)
	})
	id, secret := api.ServiceAccount()
	client, err := k0rdent.New(api.Endpoint(), k0rdent.WithTransport(transport), k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil)))
	if err != nil {
		t.Fatal(err)
	}
	pool := "gpu-workers"
	if strings.Contains(ref, "gpu-preview") {
		pool = "workers"
	}
	r := withMeta(&clusterResource{}, &Meta{Client: client, Endpoint: api.Endpoint(), Region: "us-texas-1", Project: "demo"})
	raw, s := testValue(t, r, map[string]tftypes.Value{"id": str("c1"), "region": str("us-texas-1"), "project": str("demo"),
		nameClusterType: str(ref), nameNodePool: tftypes.NewValue(tftypes.Map{ElementType: clusterPoolTFType()}, map[string]tftypes.Value{pool: clusterPoolTFValue(1)})})
	resp := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Raw: raw, Schema: s.Schema}}
	r.ModifyPlan(t.Context(), resource.ModifyPlanRequest{
		Config: tfsdk.Config{Raw: raw, Schema: s.Schema},
		Plan:   tfsdk.Plan{Raw: raw, Schema: s.Schema},
		State:  tfsdk.State{Raw: tftypes.NewValue(raw.Type(), nil), Schema: s.Schema},
	}, &resp)
	return resp, sent
}

func TestANewClusterPlanWarnsAboutARefusedClusterType(t *testing.T) {
	t.Parallel()
	const types = "/v1/regions/us-texas-1/compute/cluster-types/"
	for _, tc := range []struct {
		name, ref, want string
		exists          bool
	}{
		{"missing type", types + "gpu-none", "has no available version", false},
		{"missing version", types + "gpu-training/versions/99999999-9999-4999-8999-999999999999", "has no available version", false},
		{"draft", types + "gpu-preview/versions/ffffffff-0000-4000-8000-000000000001", "as `draft`", false},
		{"deprecated", types + "gpu-training/versions/11111111-1111-1111-1111-111111111111", "as `deprecated`", false},
		{"deprecated, and the cluster exists", types + "gpu-training/versions/11111111-1111-1111-1111-111111111111", "", true},
		{"available version", types + "gpu-training/versions/" + trainingV2, "", false},
		{"available head", types + "gpu-training", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp, sent := planNewCluster(t, tc.ref, tc.exists)
			if resp.Diagnostics.HasError() {
				t.Fatalf("the plan was refused, which stops terraform destroy: %s", diagText(resp.Diagnostics))
			}
			var got []string
			for _, d := range resp.Diagnostics.Warnings() {
				if d.Summary() == refusedTypeSummary {
					got = append(got, d.Detail())
				}
			}
			if tc.want == "" && len(got) != 0 || tc.want != "" && (len(got) != 1 || !strings.Contains(got[0], tc.want)) {
				t.Errorf("warnings %q, want %q", got, tc.want)
			}
			slices.Sort(sent)
			if unique := slices.Compact(slices.Clone(sent)); len(unique) != len(sent) {
				t.Errorf("the plan repeated a request: %q", sent)
			}
		})
	}
}

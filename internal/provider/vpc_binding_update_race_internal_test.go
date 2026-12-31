package provider

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
)

func TestVPCBindingUpdateLeavesGroupsAttachedBetweenChecks(t *testing.T) {
	groups := []string{"g1"}
	var reads, posts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost {
			posts++
			var body struct {
				SecurityGroups []string `json:"securityGroups"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			groups = body.SecurityGroups
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
		}
		writeJSON(w, map[string]any{"id": "v1", "uid": identityHeld, "state": settledState, "securityGroups": groups})
		if req.Method == http.MethodGet {
			reads++
			if reads == 3 {
				// The update has read the binding under its lock. Another writer
				// attaches a group before the next read or POST.
				groups = []string{"g1", "outside"}
			}
		}
	}))
	t.Cleanup(server.Close)

	r := withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, server.URL, time.Minute))
	prior, schema := testValue(t, r, bindingValues("v1", "g1"))
	planned, _ := testValue(t, r, bindingValues("v1", "g2"))
	req := resource.UpdateRequest{
		State: tfsdk.State{Raw: prior, Schema: schema.Schema},
		Plan:  tfsdk.Plan{Raw: planned, Schema: schema.Schema},
	}
	freshPrivate(t, &req.Private, nil)
	if ds := recordUID(t.Context(), req.Private, identityHeld); ds.HasError() {
		t.Fatal(ds)
	}
	resp := resource.UpdateResponse{State: req.State, Private: req.Private}
	r.Update(t.Context(), req, &resp)
	server.Close()

	if posts != 0 || !slices.Equal(groups, []string{"g1", "outside"}) {
		t.Errorf("sent %d POSTs and left groups %v, want no POST and [g1 outside]", posts, groups)
	}
	if !resp.Diagnostics.HasError() || !resp.State.Raw.Equal(prior) {
		t.Errorf("want an apply error that keeps the prior state, got %v and %v", resp.Diagnostics, resp.State.Raw)
	}
	containsAll(t, "the refusal", diagText(resp.Diagnostics), "security groups differ from the last read", "No update was sent",
		"terraform plan -out=vpc-binding.tfplan", "terraform apply vpc-binding.tfplan")
}

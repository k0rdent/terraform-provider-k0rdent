package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/createrun"
)

func testNetworkState(t *testing.T, id string) tfsdk.State {
	t.Helper()
	var schemaResp resource.SchemaResponse
	(&networkResource{}).Schema(context.Background(), resource.SchemaRequest{}, &schemaResp)
	object, ok := schemaResp.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	if !ok {
		t.Fatal("network schema is not an object")
	}
	values := make(map[string]tftypes.Value, len(object.AttributeTypes))
	for name, attrType := range object.AttributeTypes {
		values[name] = tftypes.NewValue(attrType, nil)
	}
	values["id"] = tftypes.NewValue(tftypes.String, id)
	return tfsdk.State{Raw: tftypes.NewValue(object, values), Schema: schemaResp.Schema}
}

// deletingNetwork answers DELETE with 204, then reads `before` for the first
// `reads` GETs and 404 after that. A negative `reads` never gets to 404.
func deletingNetwork(t *testing.T, before string, reads int32) *httptest.Server {
	var n atomic.Int32
	var sent atomic.Bool
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			sent.Store(true)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if sent.Load() && reads >= 0 && n.Add(1) > reads {
			writeTestError(t, w, http.StatusNotFound, "not found")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"id": "net", "uid": identityHeld, "type": "evpn", "state": before,
			"evpn": map[string]any{"type": "l3vpn"},
		}); err != nil {
			t.Errorf("write network: %v", err)
		}
	}))
}

func deleteNetwork(t *testing.T, server *httptest.Server, window time.Duration) resource.DeleteResponse {
	meta := testClusterMeta(t, server.URL, time.Minute)
	meta.Wait.ProvisionalFailureWindow = window
	state := testNetworkState(t, "net")
	resp := resource.DeleteResponse{State: state}
	(withMeta(&networkResource{}, meta)).Delete(context.Background(), heldDelete(t, state, identityHeld), &resp)
	return resp
}

// Destroying a failed network: the read straight after the 204 can still say
// `failed`, and that is the platform catching up, not refusing.
func TestNetworkDeleteToleratesThePriorStateBriefly(t *testing.T) {
	server := deletingNetwork(t, "failed", 3)
	defer server.Close()
	if resp := deleteNetwork(t, server, time.Minute); resp.Diagnostics.HasError() {
		t.Fatalf("delete: %v", resp.Diagnostics.Errors())
	}
}

func TestNetworkDeleteReportsARefusalAfterTheWindow(t *testing.T) {
	server := deletingNetwork(t, "active", -1)
	defer server.Close()
	resp := deleteNetwork(t, server, 10*time.Millisecond)
	if !resp.Diagnostics.HasError() {
		t.Fatal("a network still active after the window must fail the delete")
	}
	if got := resp.Diagnostics.Errors()[0].Detail(); !strings.Contains(got, `"active"`) {
		t.Errorf("error does not name the state: %s", got)
	}
}

// A destroy of an object the platform owns sends nothing: it drops the row
// and says the object is still there.
func TestADestroyForgetsAPlatformOwnedObject(t *testing.T) {
	var sent atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/auth/token") {
			writeJSON(w, map[string]any{"access_token": "t", "token_type": "Bearer", "expires_in": 900})
			return
		}
		sent.Add(1)
		writeTestError(t, w, http.StatusConflict, "platform-owned")
	}))
	defer server.Close()
	meta := testClusterMeta(t, server.URL, time.Minute)
	scope := map[string]tftypes.Value{"id": str("x1"), "region": str("test"), "project": str("test")}
	for _, tc := range []struct {
		name  string
		r     resource.Resource
		owner map[string]tftypes.Value
	}{
		{"network", withMeta(&networkResource{}, meta), map[string]tftypes.Value{"cluster_id": str("c1")}},
		{"subnet", withMeta(&subnetResource{}, meta), map[string]tftypes.Value{"network": str("n1"), "cluster_id": str("c1")}},
		{"security group", withMeta(&securityGroupResource{}, meta), map[string]tftypes.Value{"owner_kind": str("vpc")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent.Store(0)
			raw, s := testValue(t, tc.r, with(scope, tc.owner))
			state := tfsdk.State{Raw: raw, Schema: s.Schema}
			resp := resource.DeleteResponse{State: state}
			tc.r.Delete(context.Background(), resource.DeleteRequest{State: state}, &resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("delete: %v", resp.Diagnostics.Errors())
			}
			if w := resp.Diagnostics.Warnings(); len(w) != 1 ||
				w[0].Summary() != "Stopped tracking a platform-owned object rather than deleting it" {
				t.Errorf("warnings = %v", w)
			}
			if n := sent.Load(); n != 0 {
				t.Errorf("%d requests sent, want none", n)
			}
		})
	}
}

// The lock a delete takes is best effort, so a store that can't open never
// blocks a destroy.
func TestLegacyGeneratedNetworkDeleteNeedsNoReservationStore(t *testing.T) {
	const id = "tf-0123456789abcdef"
	var deleted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodDelete && strings.HasSuffix(req.URL.Path, "/"+id):
			deleted.Store(true)
			w.WriteHeader(http.StatusNoContent)
		case deleted.Load():
			writeTestError(t, w, http.StatusNotFound, "not found")
		default:
			writeJSON(w, map[string]any{"id": id, "uid": identityHeld, "state": "active", "type": "evpn",
				"evpn": map[string]string{"type": "l3vpn"}})
		}
	}))
	t.Cleanup(server.Close)
	cli := newForCLI("test", func() (*createrun.Run, error) {
		return nil, errors.New("reservation store unavailable")
	})
	meta := testClusterMeta(t, server.URL, time.Minute)
	meta.derivedIDs = derivedReservations(t, cli())
	state := testNetworkState(t, id)
	resp := resource.DeleteResponse{State: state}
	withMeta(&networkResource{}, meta).Delete(t.Context(), heldDelete(t, state, identityHeld), &resp)
	if resp.Diagnostics.HasError() || !deleted.Load() {
		t.Fatalf("legacy destroy: DELETE=%v, diagnostics=%v", deleted.Load(), resp.Diagnostics)
	}
}

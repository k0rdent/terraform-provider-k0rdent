package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// An object deleted out of band while an update reads it back is an error
// that names it, never an empty row in state. The update changes only the
// delete timeout, which every kind has.
func TestAnUpdateThatFindsTheObjectGoneSaysSo(t *testing.T) {
	for _, kind := range []string{"network", "subnet", "security group", "VPC peering", "instance group"} {
		t.Run(kind, func(t *testing.T) {
			platform, run := resumableRun(t, kind)
			platform.createState = "active"
			run.config = withOperationTimeout(t, run.config, "create", "30s")
			null := tftypes.NewValue(run.obj, nil)
			created := run.apply(context.Background(), null, run.plan(null, nil))
			if errs := diagnosticErrors(created.diags); len(errs) > 0 {
				t.Fatalf("the create failed: %v", errs)
			}
			run.config = withOperationTimeout(t, run.config, "delete", "1h")
			update := run.plan(created.state, created.private)
			platform.reap()
			got := run.apply(context.Background(), created.state, update)
			containsAll(t, "the update's error", strings.Join(diagnosticErrors(got.diags), "\n"),
				"The "+kind+" disappeared during the update", "after the change answered 404")
		})
	}
}

func withOperationTimeout(t *testing.T, config tftypes.Value, operation, d string) tftypes.Value {
	t.Helper()
	var attrs, limits map[string]tftypes.Value
	if err := config.As(&attrs); err != nil {
		t.Fatal(err)
	}
	if err := attrs["timeouts"].As(&limits); err != nil {
		t.Fatal(err)
	}
	limits[operation] = tftypes.NewValue(tftypes.String, d)
	attrs["timeouts"] = tftypes.NewValue(attrs["timeouts"].Type(), limits)
	return tftypes.NewValue(config.Type(), attrs)
}

// A delete the platform refuses with a 409 is reported, and the kind then adds
// what it knows. A security group names what still holds it.
func TestARefusedDeleteGetsTheKindsOwnExplanation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/auth/token"):
			writeJSON(w, map[string]any{"access_token": "t", "token_type": "Bearer", "expires_in": 900})
		case strings.HasSuffix(r.URL.Path, "/attachments"):
			writeJSON(w, map[string]any{"attachments": []any{map[string]any{"kind": "cluster", "id": "c1", "state": "active"}}})
		case r.Method == http.MethodDelete:
			writeTestError(t, w, http.StatusConflict, "in use")
		default:
			writeJSON(w, map[string]any{"id": "sg", "state": "active"})
		}
	}))
	defer server.Close()
	r := &securityGroupResource{meta: testClusterMeta(t, server.URL, time.Minute)}
	raw, s := testValue(t, r, map[string]tftypes.Value{"id": str("sg"), "region": str("test"), "project": str("test")})
	state := tfsdk.State{Raw: raw, Schema: s.Schema}
	resp := resource.DeleteResponse{State: state}
	r.Delete(context.Background(), resource.DeleteRequest{State: state}, &resp)

	if !resp.Diagnostics.HasError() {
		t.Fatal("a 409 to the delete was not reported")
	}
	if w := resp.Diagnostics.Warnings(); len(w) != 1 || !strings.Contains(w[0].Detail(), "cluster c1 (active)") {
		t.Errorf("warnings = %v, want the one naming the holder", w)
	}
}

package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// The platform watches an upgrade for 6h, and an upgrade can replace three
// control plane nodes one after another. An update that stops sooner reports a
// timeout for work that is on track. operation_timeout and the resource's own
// timeouts.update still win.
func TestClusterUpdateOutlastsThePlatformsUpgradeLimit(t *testing.T) {
	t.Parallel()
	const platformLimit = 6 * time.Hour
	for _, tc := range []struct {
		name, operationTimeout, own string
		atLeast, atMost             time.Duration
	}{
		{name: "unset", atLeast: platformLimit + time.Minute, atMost: 7 * time.Hour},
		{name: "in the provider block", operationTimeout: "45m", atLeast: 45 * time.Minute, atMost: 45 * time.Minute},
		{name: "on the resource", operationTimeout: "45m", own: "1h", atLeast: time.Hour, atMost: time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings, diags := resolveSettings(blockValues{OperationTimeout: tc.operationTimeout}, envMap(saEnv(nil)))
			if diags.HasError() {
				t.Fatalf("resolve: %v", diags)
			}
			own := types.StringNull()
			if tc.own != "" {
				own = types.StringValue(tc.own)
			}
			r := &clusterResource{}
			r.meta = &Meta{Wait: settings.wait()}
			u := &clusterUpdate{r: r, resp: &resource.UpdateResponse{}}
			u.plan.Timeouts = timeouts.Value{Object: types.ObjectValueMust(
				map[string]attr.Type{"create": types.StringType, "update": types.StringType, "delete": types.StringType},
				map[string]attr.Value{"create": types.StringNull(), "update": own, "delete": types.StringNull()},
			)}
			ctx, cancel := u.updateContext(context.Background())
			defer cancel()
			deadline, ok := ctx.Deadline()
			if !ok {
				t.Fatal("the update has no deadline")
			}
			if got := time.Until(deadline).Round(time.Minute); got < tc.atLeast || got > tc.atMost {
				t.Errorf("an update waits %s, want %s to %s", got, tc.atLeast, tc.atMost)
			}
		})
	}
}

// A change sent while a create takes over an existing cluster runs under the
// same limit as an update, and never past the create's own deadline.
func TestATakeoversChangeRunsUnderTheUpdateTimeout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, operationTimeout string
		create, want           time.Duration
	}{
		{name: "unset", create: 8 * time.Hour, want: DefaultClusterUpdateTimeout},
		{name: "in the provider block", operationTimeout: "45m", create: 8 * time.Hour, want: 45 * time.Minute},
		{name: "a create that ends first", create: 3 * time.Hour, want: 3 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings, diags := resolveSettings(blockValues{OperationTimeout: tc.operationTimeout}, envMap(saEnv(nil)))
			if diags.HasError() {
				t.Fatalf("resolve: %v", diags)
			}
			body := map[string]any{"id": "c1", "uid": identityHeld, "state": settledState, "displayName": "before", "clusterType": verRef(1)}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, body) }))
			t.Cleanup(server.Close)
			seen := &deadlineRecorder{base: testTransport(t)}
			client, err := k0rdent.New(server.URL, k0rdent.WithTransport(seen))
			if err != nil {
				t.Fatal(err)
			}
			r := withMeta(&clusterResource{}, &Meta{Client: client, Region: "test", Project: "test", Wait: settings.wait()})
			raw, sch := testValue(t, r, clusterValues(verRef(1), "", 2, ""))
			u := &clusterUpdate{
				r: r, h: heldTestCluster(r, identityHeld), resp: &resource.UpdateResponse{State: tfsdk.State{Raw: raw, Schema: sch.Schema}}, claim: &clusterCreateObservation{},
				state: clusterModel{State: types.StringValue(settledState), DisplayName: types.StringValue("before")},
				plan:  clusterModel{ClusterType: types.StringValue(verRef(1)), DisplayName: types.StringValue("after")},
			}
			ctx, cancel := context.WithTimeout(t.Context(), tc.create)
			defer cancel()
			pin := &objectPin{target: u.h.target, id: u.h.id, uid: u.h.uid}
			ctx = u.permit(watchPin(ctx, pin), pin)
			start := time.Now()
			u.applyClaimChanges(ctx, clusterAnswer{cluster: decodeAs[cluster.Observation](t, body)})

			seen.mu.Lock()
			defer seen.mu.Unlock()
			for _, s := range seen.sent {
				if !strings.HasPrefix(s.request, "PATCH ") {
					continue
				}
				if got := s.at.Sub(start).Round(time.Minute); !s.bounded || got != tc.want {
					t.Errorf("the change was sent with a deadline %s out, want %s", got, tc.want)
				}
				return
			}
			t.Fatalf("no change was sent: %v, %v", seen.sent, u.resp.Diagnostics)
		})
	}
}

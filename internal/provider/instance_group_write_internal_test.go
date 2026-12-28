package provider

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// Live on dev.4, a group created without `ssh_access` answered 201 and then
// settled `failed`, reason INVALID_CONFIGURATION, with the platform's fixed
// sentence for that reason as its message. The cause, a reservation with no
// SSH public keys, stayed in the platform's own logs. The diagnostic carries
// the platform's reason and message whatever the configuration, and names the
// likely cause only when the configuration left `ssh_access` out or empty, and
// only on the reason the platform reported, not on words in its message.
func TestAGroupThatFailsAfterCreateSaysWhy(t *testing.T) {
	const sentence = "the operation was rejected: the requested configuration is not valid"
	none := tftypes.NewValue(tftypes.Set{ElementType: sshUserTF}, nil)
	for name, tc := range map[string]struct {
		access  tftypes.Value
		reason  string
		message string
		advice  bool
	}{
		// `ssh_access = []` sends `"sshAccess":[]`, which the reservation
		// refuses the same way.
		"empty, invalid configuration": {tftypes.NewValue(tftypes.Set{ElementType: sshUserTF}, []tftypes.Value{}),
			"INVALID_CONFIGURATION", "", true},
		"left out, another reason whose message names this one": {none, "INSUFFICIENT_CAPACITY",
			" (it names reason INVALID_CONFIGURATION)", false},
		"left out, invalid configuration": {none, "INVALID_CONFIGURATION", "", true},
		"given, invalid configuration":    {opsAccess(), "INVALID_CONFIGURATION", "", false},
		"left out, insufficient capacity": {none, "INSUFFICIENT_CAPACITY", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			body := deletingGroupBody("failed")
			body["stateReason"], body["stateMessage"] = tc.reason, sentence+tc.message
			platform := &pendingPlatform{body: body}
			r := withMeta(&instanceGroupResource{}, testClusterMeta(t, platform.serve(t).URL, time.Minute))
			planRaw, s := testValue(t, r, with(opsGroup("active"), map[string]tftypes.Value{
				"ssh_access": tc.access, "state": tftypes.NewValue(tftypes.String, tftypes.UnknownValue),
			}))
			resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(planRaw.Type(), nil), Schema: s.Schema}}
			r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}}, &resp)

			errs := resp.Diagnostics.Errors()
			if len(errs) != 1 {
				t.Fatalf("errors = %v, want one", errs)
			}
			detail := errs[0].Detail()
			if !strings.Contains(detail, "reason "+tc.reason) || !strings.Contains(detail, sentence) {
				t.Errorf("the platform's reason and message are missing:\n%s", detail)
			}
			if got := strings.Contains(detail, "`ssh_access`"); got != tc.advice {
				t.Errorf("names ssh_access = %v, want %v:\n%s", got, tc.advice, detail)
			}
		})
	}
}

func TestInstanceGroupCreateUsesRepresentablePoolSizes(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int64
		want bool
	}{
		{"zero", 0, true},
		{"maximum", math.MaxInt32, true},
		{"negative", -1, false},
		{"above maximum", math.MaxInt32 + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, sent := groupSizeFixture(t, false)
			values := opsGroup("active")
			poolType := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"size": tftypes.Number}}
			values["node_pool"] = tftypes.NewValue(tftypes.Map{ElementType: poolType}, map[string]tftypes.Value{
				"hosts": tftypes.NewValue(poolType, map[string]tftypes.Value{"size": tftypes.NewValue(tftypes.Number, tc.size)}),
			})
			values["state"] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
			raw, schema := testValue(t, r, values)
			resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(raw.Type(), nil), Schema: schema.Schema}}
			freshPrivate(t, &resp.Private, nil)
			r.Create(t.Context(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: raw, Schema: schema.Schema}}, &resp)
			checkGroupSizeFixture(t, tc.size, tc.want, sent, resp.Diagnostics)
		})
	}
}

func TestInstanceGroupScaleUsesRepresentablePoolSizes(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int64
		want bool
	}{
		{"maximum", math.MaxInt32, true},
		{"above maximum", math.MaxInt32 + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, sent := groupSizeFixture(t, true)
			pools := func(size int64) types.Map {
				m, diags := types.MapValueFrom(t.Context(), instanceGroupPoolObjectType(),
					map[string]instanceGroupPoolModel{"hosts": {Size: types.Int64Value(size)}})
				if diags.HasError() {
					t.Fatalf("preparing node pool: %v", diags)
				}
				return m
			}
			plan, state := instanceGroupModel{NodePool: pools(tc.size)}, instanceGroupModel{NodePool: pools(1)}
			const uid = "00000000-0000-4000-8000-0000000000e3"
			diags := r.scaleUp(t.Context(), clusterTarget{region: "test", project: "test"}, deleteIdentity{id: "pig", uid: uid}, plan, state)
			checkGroupSizeFixture(t, tc.size, tc.want, sent, diags)
		})
	}
}

// groupSizeFixture simulates one group. If held is set, the group exists from
// the start. Otherwise it appears after creation.
func groupSizeFixture(t *testing.T, held bool) (*instanceGroupResource, <-chan int64) {
	t.Helper()
	sent := make(chan int64, 4)
	size := int64(1)
	created := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && !created && !held {
			writeTestError(t, w, http.StatusNotFound, "group not found")
			return
		}
		created = true
		w.Header().Set("Content-Type", "application/json")
		if req.Method == http.MethodPost {
			var body struct {
				NodePools []struct{ Size int64 }
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil || len(body.NodePools) != 1 {
				t.Errorf("reading request pool: %v, %v", body.NodePools, err)
				http.Error(w, "invalid fixture request", http.StatusBadRequest)
				return
			}
			size = body.NodePools[0].Size
			sent <- size
			if strings.HasSuffix(req.URL.Path, "/instance-groups") {
				w.WriteHeader(http.StatusCreated)
			}
		}
		group := deletingGroupBody("active")
		group["uid"] = "00000000-0000-4000-8000-0000000000e3"
		group["nodePools"] = []any{map[string]any{"nodePool": "hosts", "desiredCount": size, "readyCount": size, "notReadyCount": 0}}
		if err := json.NewEncoder(w).Encode(group); err != nil {
			t.Errorf("writing test group: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	return withMeta(&instanceGroupResource{}, testClusterMeta(t, server.URL, time.Minute)), sent
}

func checkGroupSizeFixture(t *testing.T, size int64, want bool, sent <-chan int64, diags diag.Diagnostics) {
	t.Helper()
	if want {
		if diags.HasError() || len(sent) != 1 {
			t.Fatalf("valid pool size sent %d requests, diagnostics = %v", len(sent), diags)
		}
		if got := <-sent; got != size {
			t.Errorf("pool size on wire = %d, want %d", got, size)
		}
		return
	}
	issues := diags.Errors()
	if len(sent) != 0 || len(issues) != 1 || issues[0].Summary() != "Instance group pool size is out of range" {
		t.Errorf("out-of-range pool size sent %d requests, diagnostics = %v", len(sent), diags)
	}
}

// A create that names no pool is refused before anything is sent. The platform
// refuses it too, without saying that `node_pool` is the field to fill in.
func TestAGroupCreateThatNamesNoPoolIsRefusedBeforeItIsSent(t *testing.T) {
	platform := &pendingPlatform{body: deletingGroupBody("active")}
	r := withMeta(&instanceGroupResource{}, testClusterMeta(t, platform.serve(t).URL, time.Minute))
	pool := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"size": tftypes.Number}}
	planRaw, s := testValue(t, r, with(opsGroup("active"), map[string]tftypes.Value{
		"node_pool": tftypes.NewValue(tftypes.Map{ElementType: pool}, nil),
	}))
	resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(planRaw.Type(), nil), Schema: s.Schema}}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}}, &resp)

	errs := resp.Diagnostics.Errors()
	if len(errs) != 1 || errs[0].Summary() != "An instance group needs at least one node pool" {
		t.Errorf("errors = %v, want the one that names `node_pool`", errs)
	}
	platform.mu.Lock()
	defer platform.mu.Unlock()
	if len(platform.requests) != 0 {
		t.Errorf("sent %v, want nothing", platform.requests)
	}
}

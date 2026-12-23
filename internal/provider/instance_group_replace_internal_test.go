package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/fakeserver"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

func poolMap(t *testing.T, sizes map[string]attr.Value) types.Map {
	t.Helper()
	elems := map[string]attr.Value{}
	for id, size := range sizes {
		if size == nil {
			elems[id] = types.ObjectUnknown(instanceGroupPoolObjectType().AttrTypes)
			continue
		}
		o, d := types.ObjectValue(instanceGroupPoolObjectType().AttrTypes, map[string]attr.Value{"size": size})
		if d.HasError() {
			t.Fatal(d)
		}
		elems[id] = o
	}
	m, d := types.MapValue(instanceGroupPoolObjectType(), elems)
	if d.HasError() {
		t.Fatal(d)
	}
	return m
}

func TestInstanceGroupScaleDownDescriptionMatchesTheAPI(t *testing.T) {
	page, err := os.ReadFile("../../docs/resources/instance_group.md")
	if err != nil {
		t.Fatal(err)
	}
	for source, text := range map[string]string{
		"node_pool description": schemaOf(t, &instanceGroupResource{}).Attributes[nameNodePool].GetMarkdownDescription(),
		"instance group docs":   string(page),
	} {
		for _, want := range []string{
			"count-only decrease requires guarded replacement", "scale-down request needs specific instance IDs",
			"`release_instances`", "deprovisioned hosts",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("%s does not contain %q", source, want)
			}
		}
		for _, unwanted := range []string{"scale up only", "409 CONFLICT_IMMUTABLE"} {
			if strings.Contains(text, unwanted) {
				t.Errorf("%s retains the incorrect API claim %q", source, unwanted)
			}
		}
	}
}

// A size known only at apply, such as one read from another resource, may be
// a grow. Replacing on it releases every host in the group, so the decision
// waits for the value, and Terraform makes it again when the value is known.
func TestInstanceGroupPoolsReplace(t *testing.T) {
	n, u := types.Int64Value, types.Int64Unknown()
	have := map[string]attr.Value{"gpu": n(1)}
	tests := []struct {
		name   string
		config map[string]attr.Value
		want   bool
	}{
		{"a grow scales", map[string]attr.Value{"gpu": n(3)}, false},
		{"a shrink replaces", map[string]attr.Value{"gpu": n(0)}, true},
		{"a size known only at apply waits", map[string]attr.Value{"gpu": u}, false},
		{"a pool known only at apply waits", map[string]attr.Value{"gpu": nil}, false},
		// A pool state doesn't hold is already on the group, and ModifyPlan
		// sizes it against the platform.
		{"a new pool is left to the platform's count", map[string]attr.Value{"gpu": n(1), "cpu": u}, false},
		{"a renamed pool is left to the platform's count", map[string]attr.Value{"cpu": u}, false},
	}
	raw := tftypes.NewValue(tftypes.String, "set")
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := poolMap(t, tt.config)
			var resp mapplanmodifier.RequiresReplaceIfFuncResponse
			instanceGroupPoolsRequireReplace(context.Background(), planmodifier.MapRequest{
				State: tfsdk.State{Raw: raw}, Plan: tfsdk.Plan{Raw: raw},
				StateValue: poolMap(t, have), ConfigValue: config, PlanValue: config,
			}, &resp)
			if resp.Diagnostics.HasError() {
				t.Fatal(resp.Diagnostics)
			}
			if resp.RequiresReplace != tt.want {
				t.Errorf("RequiresReplace = %v, want %v", resp.RequiresReplace, tt.want)
			}
		})
	}
}

func TestInstanceGroupPlanKeepsAGroupWithHostsLeaving(t *testing.T) {
	ctx := t.Context()
	active := k0rdent.InstanceGroupStateActive
	ready, leaving := int32(2), int32(1)
	pools := []k0rdent.NodePool{{NodePool: "workers", DesiredCount: 2, ReadyCount: &ready, NotReadyCount: &leaving}}
	config := poolMap(t, map[string]attr.Value{"workers": types.Int64Value(2)})
	refreshed, diags := instanceGroupStateFrom(ctx, k0rdent.InstanceGroup{State: &active, NodePools: &pools}, instanceGroupModel{NodePool: config})
	if diags.HasError() {
		t.Fatal(diags)
	}
	raw := tftypes.NewValue(tftypes.String, "set")
	var resp mapplanmodifier.RequiresReplaceIfFuncResponse
	instanceGroupPoolsRequireReplace(ctx, planmodifier.MapRequest{
		State: tfsdk.State{Raw: raw}, Plan: tfsdk.Plan{Raw: raw},
		StateValue: refreshed.NodePool, ConfigValue: config, PlanValue: config,
	}, &resp)
	if resp.Diagnostics.HasError() || resp.RequiresReplace {
		t.Fatalf("hosts leaving the configured pool planned a replacement: %v", resp.Diagnostics)
	}
}

func TestInstanceGroupPoolShortfallPreservesTheAppliedSize(t *testing.T) {
	active := k0rdent.InstanceGroupStateActive
	ready, notReady := int32(1), int32(0)
	pools := []k0rdent.NodePool{{NodePool: "workers", DesiredCount: 2, ReadyCount: &ready, NotReadyCount: &notReady}}
	group := instancegroup.FromWire(k0rdent.InstanceGroup{State: &active, NodePools: &pools})
	if size := instanceGroupPoolSizes(group, map[string]int64{"workers": 2})["workers"]; size != 2 {
		t.Errorf("apply size = %d, want the planned size of 2", size)
	}
	if size := instanceGroupPoolSizes(group, nil)["workers"]; size != 1 {
		t.Errorf("refresh size = %d, want the held size of 1", size)
	}
}

// The platform creates every pool on the ClusterType, and an import reads them
// all. A configuration that names fewer only stops managing the rest, which
// stay on the group, so it is not a replacement.
func TestInstanceGroupPoolLeftOutIsNotAReplacement(t *testing.T) {
	n := types.Int64Value
	raw := tftypes.NewValue(tftypes.String, "set")
	config := poolMap(t, map[string]attr.Value{"gpu-workers": n(1)})
	var resp mapplanmodifier.RequiresReplaceIfFuncResponse
	instanceGroupPoolsRequireReplace(context.Background(), planmodifier.MapRequest{
		State: tfsdk.State{Raw: raw}, Plan: tfsdk.Plan{Raw: raw},
		StateValue:  poolMap(t, map[string]attr.Value{"control-plane": n(1), "gpu-workers": n(1)}),
		ConfigValue: config, PlanValue: config,
	}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if resp.RequiresReplace {
		t.Error("RequiresReplace = true for a pool left out of the configuration, want false")
	}
}

func TestInstanceGroupReplacementModelRecovery(t *testing.T) {
	for _, late := range []bool{false, true} {
		name := "early-admission"
		if late {
			name = "late-admission"
		}
		t.Run(name, func(t *testing.T) { checkInstanceGroupReplacementModel(t, late) })
	}
}

func checkInstanceGroupReplacementModel(t *testing.T, late bool) {
	t.Helper()
	const (
		region        = "us-texas-1"
		project       = "demo"
		id            = "replacement-model-group"
		collection    = "/v1/regions/" + region + "/projects/" + project + "/compute/instance-groups"
		importCommand = "terraform import <address> " + region + "/" + project + "/" + id
	)
	platform := startReplacementFake(t)
	seed := replacementGroupRun(t, platform, platform.URL, id, 1, 1, true)
	null := tftypes.NewValue(seed.obj, nil)
	original := seed.apply(t.Context(), null, seed.plan(null, nil))
	if original.state.IsNull() || len(diagnosticErrors(original.diags)) != 0 {
		t.Fatalf("seed group: %s", protoDiagText(original.diags))
	}
	oldUID := replacementUID(t, platform, collection+"/"+id)
	replacement := replacementGroupRun(t, platform, platform.URL, id, 2, 0, true)
	change := replacement.plan(original.state, original.private)
	if len(change.replace) == 0 {
		t.Fatal("shrinking a pool must replace the group")
	}
	deleted := replacement.destroy(original.state, change.private)
	if !deleted.state.IsNull() || len(diagnosticErrors(deleted.diags)) != 0 {
		t.Fatalf("delete before replacement: %s", protoDiagText(deleted.diags))
	}

	interruptReplacementGroup(t, platform, collection, id, late)
	uid := replacementUID(t, platform, collection+"/"+id)
	if uid == "" || uid == oldUID {
		t.Fatalf("replacement UID = %q, prior UID = %q", uid, oldUID)
	}

	for _, run := range []*protocolRun{replacement, replacementGroupRun(t, platform, platform.URL, id, 2, 0, false)} {
		plan := run.plan(null, nil)
		if got := strings.Join(plan.warnings, "\n"); !strings.Contains(got, importCommand) {
			t.Errorf("retry plan warnings = %q, want %q", got, importCommand)
		}
	}
	refused := replacement.apply(t.Context(), null, replacement.plan(null, nil))
	if !refused.state.IsNull() || len(diagnosticErrors(refused.diags)) == 0 ||
		!strings.Contains(protoDiagText(refused.diags), importCommand) {
		t.Fatalf("retry must refuse adoption and show the import command: %s", protoDiagText(refused.diags))
	}
	if got := replacementUID(t, platform, collection+"/"+id); got != uid {
		t.Fatalf("retry changed UID from %q to %q", uid, got)
	}
}

func interruptReplacementGroup(t *testing.T, platform *fakeserver.Fake, collection, id string, late bool) {
	t.Helper()
	ctx, interrupt := context.WithCancel(t.Context())
	defer interrupt()
	queued := make(chan func() int, 1)
	upstream, err := url.Parse(platform.URL)
	if err != nil {
		t.Fatal(err)
	}
	forward := &httputil.ReverseProxy{
		Rewrite:   func(r *httputil.ProxyRequest) { r.SetURL(upstream) },
		Transport: testTransport(t),
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != collection {
			forward.ServeHTTP(w, r)
			return
		}
		admit, err := queueReplacement(t.Context(), r, forward)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if !late {
			status := admit()
			admit = func() int { return status }
		}
		queued <- admit
		interrupt()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer proxy.Close()
	interrupted := replacementGroupRun(t, platform, proxy.URL, id, 2, 0, true)
	null := tftypes.NewValue(interrupted.obj, nil)
	lost := interrupted.apply(ctx, null, interrupted.plan(null, nil))
	if !lost.state.IsNull() || len(diagnosticErrors(lost.diags)) == 0 {
		t.Fatalf("interrupted apply must lose its result: %s", protoDiagText(lost.diags))
	}
	select {
	case admit := <-queued:
		if status := admit(); status != http.StatusCreated {
			t.Fatalf("replacement create returned HTTP %d", status)
		}
	default:
		t.Fatalf("the runner stopped before dispatching the replacement create: %s", protoDiagText(lost.diags))
	}
}

func replacementGroupRun(t *testing.T, fake *fakeserver.Fake, endpoint, id string, cpu, gpu int64, allowReplace bool) *protocolRun {
	t.Helper()
	pool := poolMap(t, map[string]attr.Value{"cpu-workers": types.Int64Value(cpu), "gpu-workers": types.Int64Value(gpu)})
	value, err := pool.ToTerraformValue(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p := &aiProvider{version: "test", lookupEnv: envMap(saEnv(map[string]string{
		EnvVar(envClientID):     fake.Secrets["FAKE_CLIENT_ID"],
		EnvVar(envClientSecret): fake.Secrets["FAKE_CLIENT_SECRET"],
	}))}
	return newProtocolRunWithProvider(t, endpoint, instanceGroupResourceSuffix, map[string]tftypes.Value{
		"id":            str(id),
		"project":       str("demo"),
		"region":        str("us-texas-1"),
		"cluster_type":  str("/v1/regions/us-texas-1/compute/cluster-types/mixed-cpu-gpu"),
		nameNodePool:    value,
		"allow_replace": tftypes.NewValue(tftypes.Bool, allowReplace),
	}, nil, p)
}

func startReplacementFake(t *testing.T) *fakeserver.Fake {
	t.Helper()
	dir := t.TempDir()
	bin, err := providerFakeBin()
	if err != nil {
		t.Fatal(err)
	}
	fake, err := fakeserver.Start(fakeserver.Options{
		Bin: bin, SecretsFile: filepath.Join(dir, "creds"), URLFile: filepath.Join(dir, "url"), Log: io.Discard, Owned: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := fake.Kill(); err != nil {
			t.Error(err)
		}
	})
	return fake
}

func queueReplacement(ctx context.Context, incoming *http.Request, proxy http.Handler) (func() int, error) {
	body, err := io.ReadAll(incoming.Body)
	if err != nil {
		return nil, err
	}
	request := incoming.Clone(ctx)
	request.Body = io.NopCloser(bytes.NewReader(body))
	return func() int {
		reply := httptest.NewRecorder()
		proxy.ServeHTTP(reply, request)
		return reply.Code
	}, nil
}

func replacementUID(t *testing.T, fake *fakeserver.Fake, path string) string {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fake.URL+"/_harness/store"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+fake.Secrets["FAKE_OWNER_TOKEN"])
	client := &http.Client{Transport: testTransport(t)}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("read group: HTTP %d", response.StatusCode)
	}
	var group struct {
		UID string `json:"uid"`
	}
	if err := json.NewDecoder(response.Body).Decode(&group); err != nil {
		t.Fatal(err)
	}
	return group.UID
}

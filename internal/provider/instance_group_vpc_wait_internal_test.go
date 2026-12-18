package provider

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/fakeserver"
)

func ownedVPCInstanceGroupRun(t *testing.T, fake *fakeserver.Fake, id, typeID string, window time.Duration) *protocolRun {
	t.Helper()
	poolID := "workers"
	if typeID == "mixed-cpu-gpu" {
		poolID = "cpu-workers"
	}
	pool := poolMap(t, map[string]attr.Value{poolID: types.Int64Value(1)})
	value, err := pool.ToTerraformValue(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	testProvider := &ownedVPCWaitProvider{
		t: t, window: window, interval: 5 * time.Millisecond,
		aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(map[string]string{
			EnvVar(envClientID): fake.Secrets["FAKE_CLIENT_ID"], EnvVar(envClientSecret): fake.Secrets["FAKE_CLIENT_SECRET"],
		}))},
	}
	return newProtocolRunWithProvider(t, fake.URL, instanceGroupResourceSuffix, map[string]tftypes.Value{
		"id": str(id), "project": str(formalProject), "region": str(formalRegion),
		"cluster_type": str("/v1/regions/" + formalRegion + "/compute/cluster-types/" + typeID),
		nameNodePool:   value, "allow_replace": tftypes.NewValue(tftypes.Bool, true),
	}, map[string]string{"create": "2s"}, testProvider)
}

func createOwnedVPCInstanceGroup(t *testing.T, run *protocolRun, fake *fakeserver.Fake, emptyLists int) applied {
	t.Helper()
	null := tftypes.NewValue(run.obj, nil)
	planned := run.plan(null, nil)
	if code := fakeserver.SetEmptyOwnedVPCLists(fake.URL, fake.Secrets["FAKE_OWNER_TOKEN"], emptyLists); code != http.StatusNoContent {
		t.Fatalf("arming %d empty owned-VPC lists answered HTTP %d", emptyLists, code)
	}
	created := run.apply(t.Context(), null, planned)
	conforms(t, planned.state, created.state)
	return created
}

func TestInstanceGroupCreateWaitsForItsOwnedVPC(t *testing.T) {
	fake := startLifecycleFake(t)
	run := ownedVPCInstanceGroupRun(t, fake, "group-vpc-late", "mixed-cpu-gpu", 40*time.Millisecond)
	created := createOwnedVPCInstanceGroup(t, run, fake, 2)

	if len(created.diags) != 0 {
		t.Fatalf("create diagnostics, want none:\n%s", protoDiagText(created.diags))
	}
	if got := ownedVPCFromState(t, created.state); got == nil || *got != "vpc-group-vpc-late" {
		t.Errorf("vpc = %v, want vpc-group-vpc-late", got)
	}
	if got := ownedVPCListRequests(t, fake); got != 3 {
		t.Errorf("owned-VPC lists = %d, want the two empty answers and one visible answer", got)
	}
}

func TestInstanceGroupCreateWithVisibleVPCSkipsTypeVersionRead(t *testing.T) {
	fake := startLifecycleFake(t)
	run := ownedVPCInstanceGroupRun(t, fake, "group-vpc-immediate", "mixed-cpu-gpu", 40*time.Millisecond)
	created := createOwnedVPCInstanceGroup(t, run, fake, 0)

	if len(created.diags) != 0 {
		t.Fatalf("create diagnostics, want none:\n%s", protoDiagText(created.diags))
	}
	if got := ownedVPCFromState(t, created.state); got == nil || *got != "vpc-group-vpc-immediate" {
		t.Errorf("vpc = %v, want vpc-group-vpc-immediate", got)
	}
	if got := ownedVPCListRequests(t, fake); got != 1 {
		t.Errorf("owned-VPC lists = %d, want the immediate visible answer only", got)
	}
	path := "/v1/regions/" + formalRegion + "/compute/cluster-types/mixed-cpu-gpu/versions/abababab-0000-4000-8000-000000000001"
	if got := fakeRequestCount(t, fake, http.MethodGet, path); got != 0 {
		t.Errorf("ClusterType version GETs = %d, want none after a non-empty first owned-VPC list", got)
	}
}

func TestInstanceGroupCreateWithNoVPCDoesNotWait(t *testing.T) {
	fake := startLifecycleFakeWithVPCWaitTypes(t)
	run := ownedVPCInstanceGroupRun(t, fake, "group-no-vpc", "bare-metal-no-vpc", 30*time.Millisecond)
	created := createOwnedVPCInstanceGroup(t, run, fake, 100)

	if len(created.diags) != 0 {
		t.Fatalf("create diagnostics, want none:\n%s", protoDiagText(created.diags))
	}
	if got := ownedVPCFromState(t, created.state); got != nil {
		t.Errorf("vpc = %q, want null for a type with no VPCs", *got)
	}
	if got := ownedVPCListRequests(t, fake); got != 1 {
		t.Errorf("owned-VPC lists = %d, want one lookup and no wait", got)
	}
}

func TestInstanceGroupCreateWarnsWhenItsOwnedVPCStaysMissing(t *testing.T) {
	fake := startLifecycleFake(t)
	run := ownedVPCInstanceGroupRun(t, fake, "group-vpc-missing", "mixed-cpu-gpu", 30*time.Millisecond)
	created := createOwnedVPCInstanceGroup(t, run, fake, 100)

	if errs := diagnosticErrors(created.diags); len(errs) != 0 {
		t.Fatalf("create failed instead of keeping the instance group: %v", errs)
	}
	if created.state.IsNull() {
		t.Fatal("create dropped the instance group from state")
	}
	if got := ownedVPCFromState(t, created.state); got != nil {
		t.Errorf("vpc = %q, want null while the owned-VPC list stays empty", *got)
	}
	text := protoDiagText(created.diags)
	for _, want := range []string{"instance group", "VPC", "`vpc` null", "ready to use", "Run apply again"} {
		if !strings.Contains(text, want) {
			t.Errorf("warning does not contain %q:\n%s", want, text)
		}
	}
	if got := ownedVPCListRequests(t, fake); got < 2 {
		t.Errorf("owned-VPC lists = %d, want retries until the injected bound", got)
	}
}

func TestInstanceGroupCreateWarnsWhenItsTypeVersionCannotBeRead(t *testing.T) {
	fake := startLifecycleFakeWithVPCWaitTypes(t)
	run := ownedVPCInstanceGroupRun(t, fake, "group-vpc-unconfirmed", "bare-metal-unreadable-vpc", 30*time.Millisecond)
	created := createOwnedVPCInstanceGroup(t, run, fake, 100)

	if errs := diagnosticErrors(created.diags); len(errs) != 0 {
		t.Fatalf("create failed instead of keeping the instance group: %v", errs)
	}
	if got := ownedVPCFromState(t, created.state); got != nil {
		t.Errorf("vpc = %q, want null after the fallback lookup", *got)
	}
	text := protoDiagText(created.diags)
	for _, want := range []string{"VPC couldn't be confirmed", "ready to use", "Run apply again", "injected cluster type version read failure"} {
		if !strings.Contains(text, want) {
			t.Errorf("warning does not contain %q:\n%s", want, text)
		}
	}
	if got := ownedVPCListRequests(t, fake); got != 1 {
		t.Errorf("owned-VPC lists = %d, want the single fallback lookup", got)
	}
}

func TestInstanceGroupReadbackWithNonActiveStateDoesNotWaitForItsOwnedVPC(t *testing.T) {
	const clusterType = "/v1/regions/test/compute/cluster-types/mixed-cpu-gpu/versions/abababab-0000-4000-8000-000000000001"
	var lists atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		switch r.URL.Path {
		case "/v1/regions/test/projects/test/compute/instance-groups/g1":
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"id": "g1", "uid": identityHeld, "state": "creating", "clusterType": clusterType,
				"nodePools": []any{}, "securityGroups": []any{}, "sshAccess": []any{},
			})
		case "/v1/regions/test/projects/test/networking/vpcs":
			lists.Add(1)
			writeTestJSON(t, w, http.StatusOK, map[string]any{"items": []any{}})
		case clusterType:
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"networkSchema": map[string]any{
					"networks": []any{},
					"vpcs":     []any{map[string]any{"id": "fabric", "backend": "nico"}},
				},
			})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	meta := testClusterMeta(t, server.URL, time.Second)
	meta.Wait.OwnedVPCWindow = 30 * time.Millisecond
	meta.Wait.OwnedVPCInterval = time.Millisecond
	r := &instanceGroupResource{meta: meta}
	target := clusterTarget{region: "test", project: "test"}
	got, found, diags := r.readAfterCreate(t.Context(), target, "g1", instanceGroupModel{
		ClusterType: types.StringValue(clusterType),
	})

	if !found {
		t.Fatal("readback dropped the creating instance group")
	}
	if got.State.ValueString() != "creating" {
		t.Errorf("state = %q, want creating", got.State.ValueString())
	}
	if got := lists.Load(); got != 1 {
		t.Errorf("owned-VPC lists during creating readback = %d, want one lookup and no wait", got)
	}
	if len(diags) != 0 {
		t.Fatalf("creating readback diagnostics, want none: %v", diags)
	}
}

func TestInstanceGroupReadDoesNotWaitForItsOwnedVPC(t *testing.T) {
	fake := startLifecycleFake(t)
	run := ownedVPCInstanceGroupRun(t, fake, "group-vpc-read-once", "mixed-cpu-gpu", 30*time.Millisecond)
	created := createOwnedVPCInstanceGroup(t, run, fake, 0)
	if got := ownedVPCFromState(t, created.state); got == nil {
		t.Fatal("seed create has no VPC")
	}
	if code := fakeserver.SetEmptyOwnedVPCLists(fake.URL, fake.Secrets["FAKE_OWNER_TOKEN"], 100); code != http.StatusNoContent {
		t.Fatalf("arming an empty read answered HTTP %d", code)
	}

	before := ownedVPCListRequests(t, fake)
	state, _ := run.read(created.state, created.private)
	if got := ownedVPCListRequests(t, fake); got != before+1 {
		t.Errorf("owned-VPC lists during read = %d, want 1", got-before)
	}
	if got := ownedVPCFromState(t, state); got != nil {
		t.Errorf("vpc = %q, want null from the empty read", *got)
	}
}

package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/fakeserver"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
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
	run := ownedVPCInstanceGroupRun(t, fake, "group-vpc-late", "mixed-cpu-gpu", time.Second)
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
	run := ownedVPCInstanceGroupRun(t, fake, "group-vpc-immediate", "mixed-cpu-gpu", time.Second)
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

// API v1.3.3 refuses a group without `ssh_access` on hosts that need it. The
// error has to carry the platform's reason, and nothing may reach state.
func TestInstanceGroupCreateReportsRequiredSSHAccess(t *testing.T) {
	fake := startLifecycleFakeWithVPCWaitTypes(t)
	run := ownedVPCInstanceGroupRun(t, fake, "group-no-ssh", "bare-metal-nico", 30*time.Millisecond)
	null := tftypes.NewValue(run.obj, nil)
	refused := run.apply(t.Context(), null, run.plan(null, nil))

	text := protoDiagText(refused.diags)
	if len(diagnosticErrors(refused.diags)) == 0 || !strings.Contains(text, "sshAccess: required") {
		t.Errorf("diagnostics don't carry the platform's reason:\n%s", text)
	}
	if !refused.state.IsNull() {
		t.Error("the refused create left an instance group in state")
	}
}

func TestInstanceGroupCreateWarnsWhenItsOwnedVPCStaysMissing(t *testing.T) {
	fake := startLifecycleFake(t)
	run := ownedVPCInstanceGroupRun(t, fake, "group-vpc-missing", "mixed-cpu-gpu", 200*time.Millisecond)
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
	for _, want := range []string{"instance group", "VPC", "`vpc` null", "ready to use", "Run apply again once the API lists the VPC"} {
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
	for _, want := range []string{"VPC couldn't be confirmed", "ready to use", "Run apply again once the API lists the VPC", "injected cluster type version read failure"} {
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
	r := withMeta(&instanceGroupResource{}, meta)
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

func readActiveGroupWithVPCLists(t *testing.T, window time.Duration,
	answer func(int) (int, map[string]any),
) (instanceGroupModel, diag.Diagnostics, int32) {
	t.Helper()
	return readActiveGroupWithVPCListsAndType(t, true, window, answer)
}

func readActiveGroupWithVPCListsAndType(t *testing.T, typeHasVPC bool, window time.Duration,
	answer func(int) (int, map[string]any),
) (instanceGroupModel, diag.Diagnostics, int32) {
	t.Helper()
	return readActiveGroupWithVPCListsAndTypeStatus(t, typeHasVPC, http.StatusOK, window, answer)
}

func readActiveGroupWithVPCListsAndTypeStatus(t *testing.T, typeHasVPC bool, typeStatus int, window time.Duration,
	answer func(int) (int, map[string]any),
) (instanceGroupModel, diag.Diagnostics, int32) {
	t.Helper()
	return readActiveGroupWithVPCListsAndTypeStatusContext(t.Context(), t, typeHasVPC, typeStatus, window, answer)
}

func readActiveGroupWithVPCListsAndTypeStatusContext(ctx context.Context, t *testing.T, typeHasVPC bool, typeStatus int, window time.Duration,
	answer func(int) (int, map[string]any),
) (instanceGroupModel, diag.Diagnostics, int32) {
	t.Helper()
	const clusterType = "/v1/regions/test/compute/cluster-types/mixed-cpu-gpu/versions/abababab-0000-4000-8000-000000000001"
	var answers, lists atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/regions/test/projects/test/compute/instance-groups/g1":
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"id": "g1", "uid": identityHeld, "state": "active", "clusterType": clusterType,
				"nodePools": []any{}, "securityGroups": []any{}, "sshAccess": []any{},
			})
		case "/v1/regions/test/projects/test/networking/vpcs":
			status, body := answer(int(answers.Add(1)))
			writeTestJSON(t, w, status, body)
		case clusterType:
			if typeStatus != http.StatusOK {
				writeTestJSON(t, w, typeStatus, map[string]any{"error": map[string]any{
					"code": typeStatus, "message": "injected cluster type version read failure",
				}})
				return
			}
			var vpcs []any
			if typeHasVPC {
				vpcs = []any{map[string]any{"id": "fabric", "backend": "nico"}}
			}
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"networkSchema": map[string]any{"networks": []any{}, "vpcs": vpcs},
			})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	httpClient := &http.Client{Transport: testTransport(t)}
	client, err := k0rdent.NewClientWithResponses(server.URL, k0rdent.WithHTTPClient(doerFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/v1/regions/test/projects/test/networking/vpcs" {
			lists.Add(1)
		}
		return httpClient.Do(req)
	})))
	if err != nil {
		t.Fatal(err)
	}
	meta := &Meta{Client: client, Region: "test", Project: "test",
		Wait: waitConfig{Timeout: time.Second, Interval: time.Microsecond}}
	meta.Wait.OwnedVPCWindow = window
	meta.Wait.OwnedVPCInterval = time.Millisecond
	r := withMeta(&instanceGroupResource{}, meta)
	got, found, diags := r.readAfterCreate(ctx, clusterTarget{region: "test", project: "test"}, "g1", instanceGroupModel{
		ClusterType: types.StringValue(clusterType),
	})
	if !found {
		t.Fatal("readback dropped the active instance group")
	}
	return got, diags, lists.Load()
}

func TestOwnedVPCListWarningRequiresAnUnverifiedListDiagnostic(t *testing.T) {
	var list, output, last diag.Diagnostics
	list.AddError("The list of VPCs could not be verified", "An unrelated failure")
	if observeOwnedVPCList(t.Context(), &output, &last, list, types.StringNull()) {
		t.Fatal("a failed list was accepted")
	}
	if len(output) != 0 || !last.Equal(list) {
		t.Fatalf("warnings = %v, last list error = %v", output, last)
	}
}

func TestReviewFirstOwnedVPCListFailure(t *testing.T) {
	got, diags, lists := readActiveGroupWithVPCLists(t, time.Second, func(call int) (int, map[string]any) {
		if call == 1 {
			return http.StatusInternalServerError, map[string]any{"error": map[string]any{
				"code": 500, "message": "transient first VPC list failure",
			}}
		}
		return http.StatusOK, map[string]any{"vpcs": []any{map[string]any{"id": "vpc-g1", "state": "active"}}}
	})
	if diags.HasError() || got.VPC.ValueString() != "vpc-g1" || lists != 2 {
		t.Errorf("lists=%d vpc=%q error=%v; want a visible VPC after the first list is retried", lists, got.VPC.ValueString(), diags.HasError())
	}
}

func TestInstanceGroupNoVPCSkipsWaitAfterFirstListError(t *testing.T) {
	got, diags, lists := readActiveGroupWithVPCListsAndType(t, false, time.Second, func(call int) (int, map[string]any) {
		if call == 1 {
			return http.StatusInternalServerError, map[string]any{"error": map[string]any{
				"code": 500, "message": "first VPC list failure",
			}}
		}
		return http.StatusOK, map[string]any{"vpcs": []any{}}
	})
	if diags.HasError() || !got.VPC.IsNull() || lists != 1 {
		t.Errorf("lists=%d vpc=%q error=%v; want one irrelevant list and no wait for a type with no VPC", lists, got.VPC.ValueString(), diags.HasError())
	}
	if text := diagText(diags); strings.Contains(text, "VPC was not visible") {
		t.Errorf("a type with no VPC warned that its VPC was not visible:\n%s", text)
	}
}

func TestInstanceGroupFirstListFailureRetriesRegardlessOfTypeRead(t *testing.T) {
	for _, test := range []struct {
		name       string
		typeStatus int
	}{
		{name: "type read works", typeStatus: http.StatusOK},
		{name: "type read fails", typeStatus: http.StatusInternalServerError},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, diags, lists := readActiveGroupWithVPCListsAndTypeStatus(t, true, test.typeStatus, time.Second,
				func(call int) (int, map[string]any) {
					if call == 1 {
						return http.StatusInternalServerError, map[string]any{"error": map[string]any{
							"code": 500, "message": "first VPC list failure",
						}}
					}
					return http.StatusOK, map[string]any{"vpcs": []any{map[string]any{"id": "vpc-g1", "state": "active"}}}
				})
			if diags.HasError() || got.VPC.ValueString() != "vpc-g1" || lists != 2 {
				t.Errorf("lists=%d vpc=%q error=%v; want two lists and vpc-g1 without an error", lists, got.VPC.ValueString(), diags.HasError())
			}
		})
	}
}

func TestInstanceGroupTypeReadFailureIsSilentWhenRetryFindsVPC(t *testing.T) {
	got, diags, lists := readActiveGroupWithVPCListsAndTypeStatus(t, true, http.StatusInternalServerError, time.Second,
		func(call int) (int, map[string]any) {
			if call == 1 {
				return http.StatusInternalServerError, map[string]any{"error": map[string]any{
					"code": 500, "message": "first VPC list failure",
				}}
			}
			return http.StatusOK, map[string]any{"vpcs": []any{map[string]any{"id": "vpc-g1", "state": "active"}}}
		})
	if diags.HasError() || got.VPC.ValueString() != "vpc-g1" || lists != 2 {
		t.Fatalf("lists=%d vpc=%q error=%v; want two lists and vpc-g1 without an error", lists, got.VPC.ValueString(), diags.HasError())
	}
	if text := diagText(diags); text != "" {
		t.Errorf("diagnostics after the retry found the VPC, want none:\n%s", text)
	}
}

func TestInstanceGroupTypeReadFailureWarningUsesFinalLookupCount(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	got, diags, lists := readActiveGroupWithVPCListsAndTypeStatusContext(ctx, t, true, http.StatusInternalServerError, time.Hour,
		func(call int) (int, map[string]any) {
			switch call {
			case 1:
				return http.StatusInternalServerError, map[string]any{"error": map[string]any{
					"code": 500, "message": "first VPC list failure",
				}}
			case 3:
				cancel(context.DeadlineExceeded)
			}
			return http.StatusOK, map[string]any{"vpcs": []any{}}
		})
	if diags.HasError() || !got.VPC.IsNull() || lists != 3 {
		t.Fatalf("lists=%d vpc=%q error=%v; want two completed lists and a cut-off third without an error", lists, got.VPC.ValueString(), diags.HasError())
	}
	want := `The instance group's VPC couldn't be confirmed
The instance group "g1" settled, but its bound ClusterType version couldn't be read, so whether it owns a VPC couldn't be confirmed. The instance group is ready to use, and state keeps it with ` + "`vpc`" + ` null after 2 VPC lookups. Run apply again once the API lists the VPC: it reads the VPC's id and creates anything that uses ` + "`vpc`" + `. An empty list or a type without a VPC leaves it null.

Could not read the instance group's version of the cluster type

The platform answered 500 Internal Server Error.

injected cluster type version read failure

The platform returned a server error. Apply again later. If it keeps failing, report it to the platform team with the time of the failure and any operation or request IDs shown below.
The instance group's VPC was not visible after create
The instance group "g1" settled, but no VPC was listed when the post-create wait ended. The instance group is ready to use, and state keeps it with ` + "`vpc`" + ` null. Run apply again once the API lists the VPC: it reads the VPC's id and creates anything that uses ` + "`vpc`" + `. An empty list leaves it null.
`
	if text := diagText(diags); text != want {
		t.Errorf("diagnostics after the retry left vpc null:\n--- got ---\n%s--- want ---\n%s", text, want)
	}
}

func TestInstanceGroupTypeReadFailureCountsOnlyCompletedVPCLists(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var lists atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/regions/test/projects/test/networking/vpcs" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		switch lists.Add(1) {
		case 1, 2:
			writeTestJSON(t, w, http.StatusOK, map[string]any{"vpcs": []any{}})
		default:
			cancel()
			<-r.Context().Done()
		}
	}))
	t.Cleanup(server.Close)

	meta := testClusterMeta(t, server.URL, time.Second)
	meta.Wait.OwnedVPCWindow = time.Hour
	meta.Wait.OwnedVPCInterval = time.Millisecond
	target := clusterTarget{region: "test", project: "test"}
	out, first := ownedVPC(ctx, meta, target, k0rdent.VPCOwnerKindInstanceGroup, identityHeld)
	out, diags, lookups := ownedVPCAfterCreateObservedCount(ctx, ownedVPCLookup{
		meta: meta, target: target, ownerKind: instanceGroupKind, ownerID: "g1", kind: k0rdent.VPCOwnerKindInstanceGroup, uid: identityHeld,
	}, out, first)
	if diags.HasError() || !out.IsNull() || lists.Load() != 3 {
		t.Fatalf("lists=%d vpc=%q error=%v; want a cut-off third list and a null VPC without an error", lists.Load(), out.ValueString(), diags.HasError())
	}
	var warning diag.Diagnostics
	addInstanceGroupTypeWarning(&warning, "g1", nil, lookups, false)
	if text := diagText(warning); !strings.Contains(text, "after 2 VPC lookups") {
		t.Errorf("a cut-off third list was counted:\n%s", text)
	}
}

func TestInstanceGroupInterruptedFirstListReportsNoCompletedLookup(t *testing.T) {
	const clusterType = "/v1/regions/test/compute/cluster-types/mixed-cpu-gpu/versions/abababab-0000-4000-8000-000000000001"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var lists atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/regions/test/projects/test/networking/vpcs":
			lists.Add(1)
			cancel()
			<-r.Context().Done()
		case clusterType:
			writeTestJSON(t, w, http.StatusInternalServerError, map[string]any{"error": map[string]any{
				"code": http.StatusInternalServerError, "message": "injected cluster type version read failure",
			}})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	meta := testClusterMeta(t, server.URL, time.Second)
	meta.Wait.OwnedVPCWindow = time.Hour
	meta.Wait.OwnedVPCInterval = time.Millisecond
	r := withMeta(&instanceGroupResource{}, meta)
	out, diags := r.vpcAfterCreate(ctx, clusterTarget{region: "test", project: "test"},
		instancegroup.FromWire(k0rdent.InstanceGroup{Id: "g1", ClusterType: clusterType}), identityHeld)
	if diags.HasError() || !out.IsNull() || lists.Load() != 1 {
		t.Fatalf("lists=%d vpc=%q error=%v; want the interrupted first list and a null VPC without an error", lists.Load(), out.ValueString(), diags.HasError())
	}
	text := diagText(diags)
	containsAll(t, "interruption", text, "Only once the API lists it", "type without a VPC")
	if !strings.Contains(text, "before any VPC lookup finished") {
		t.Errorf("the type warning counts the interrupted first list:\n%s", text)
	}
	if !strings.Contains(text, "The instance group \"g1\" settled, but its bound ClusterType version couldn't be read, "+
		"so whether it owns a VPC couldn't be confirmed because the post-create wait was interrupted before any VPC lookup finished.") {
		t.Errorf("the type warning doesn't mention the interrupt:\n%s", text)
	}
	if strings.Contains(text, "The last VPC list failed") {
		t.Errorf("the interrupted warning reports the cancel-cut list as failed:\n%s", text)
	}
}

func TestInstanceGroupInterruptedClusterTypeReadReportsInterrupt(t *testing.T) {
	const clusterType = "/v1/regions/test/compute/cluster-types/mixed-cpu-gpu/versions/abababab-0000-4000-8000-000000000001"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var lists atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/regions/test/projects/test/networking/vpcs":
			lists.Add(1)
			writeTestJSON(t, w, http.StatusOK, map[string]any{"vpcs": []any{}, "totalCount": 0})
		case clusterType:
			cancel()
			<-r.Context().Done()
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	meta := testClusterMeta(t, server.URL, time.Second)
	meta.Wait.OwnedVPCWindow = time.Hour
	meta.Wait.OwnedVPCInterval = time.Millisecond
	r := withMeta(&instanceGroupResource{}, meta)
	out, diags := r.vpcAfterCreate(ctx, clusterTarget{region: "test", project: "test"},
		instancegroup.FromWire(k0rdent.InstanceGroup{Id: "g1", ClusterType: clusterType}), identityHeld)
	if diags.HasError() || !out.IsNull() || lists.Load() != 1 {
		t.Fatalf("lists=%d vpc=%q error=%v; want one completed empty list and an interrupted type read", lists.Load(), out.ValueString(), diags.HasError())
	}
	text := diagText(diags)
	if !strings.Contains(text, "post-create wait was interrupted after 1 VPC lookup") ||
		!strings.Contains(text, "Only once the API lists it") ||
		strings.Contains(text, "Run apply again once the API lists the VPC") {
		t.Errorf("the type warning doesn't report the interrupted type read:\n%s", text)
	}
	if !strings.Contains(text, "context canceled") {
		t.Errorf("the interrupted type read's cause is missing:\n%s", text)
	}
}

func TestInstanceGroupRetryKeepsFirstListWarning(t *testing.T) {
	got, diags, lists := readActiveGroupWithVPCLists(t, time.Second, func(call int) (int, map[string]any) {
		if call <= 1+offsetRereads {
			return http.StatusOK, map[string]any{"vpcs": []any{}, "totalCount": 1}
		}
		return http.StatusOK, map[string]any{"vpcs": []any{map[string]any{"id": "vpc-g1", "state": "active"}}, "totalCount": 1}
	})
	if diags.HasError() || got.VPC.ValueString() != "vpc-g1" || lists != 5 {
		t.Fatalf("lists=%d vpc=%q error=%v; want the unstable list followed by a visible VPC", lists, got.VPC.ValueString(), diags.HasError())
	}
	if text := diagText(diags); !strings.Contains(text, "list of VPCs changed while it was read") {
		t.Errorf("the first list's warning was dropped after the retry:\n%s", text)
	}
}

func TestInstanceGroupCreateRetriesATransientVPCListFailure(t *testing.T) {
	got, diags, lists := readActiveGroupWithVPCLists(t, time.Second, func(call int) (int, map[string]any) {
		switch call {
		case 1:
			return http.StatusOK, map[string]any{"vpcs": []any{}}
		case 2:
			return http.StatusInternalServerError, map[string]any{"error": map[string]any{
				"code": 500, "message": "transient VPC list failure",
			}}
		default:
			return http.StatusOK, map[string]any{"vpcs": []any{map[string]any{"id": "vpc-g1", "state": "active"}}}
		}
	})
	if diags.HasError() {
		t.Fatalf("a transient VPC list failure failed the create readback: %s", diagText(diags))
	}
	if got.VPC.ValueString() != "vpc-g1" {
		t.Errorf("vpc = %q, want vpc-g1", got.VPC.ValueString())
	}
	if lists != 3 {
		t.Errorf("owned-VPC lists = %d, want empty, failed, then visible", lists)
	}
}

func TestInstanceGroupCreateWarnsWithTheLastVPCListError(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	got, diags, lists := readActiveGroupWithVPCListsAndTypeStatusContext(ctx, t, true, http.StatusOK, time.Hour, func(call int) (int, map[string]any) {
		if call == 1 {
			return http.StatusOK, map[string]any{"vpcs": []any{}}
		}
		if call == 4 {
			cancel(context.DeadlineExceeded)
		}
		message := "first VPC list failure"
		if call > 2 {
			message = "last VPC list failure"
		}
		return http.StatusInternalServerError, map[string]any{"error": map[string]any{"code": 500, "message": message}}
	})
	if diags.HasError() {
		t.Fatalf("VPC list exhaustion failed the create readback instead of keeping the group: %s", diagText(diags))
	}
	if !got.VPC.IsNull() {
		t.Errorf("vpc = %q, want null after list exhaustion", got.VPC.ValueString())
	}
	text := diagText(diags)
	for _, want := range []string{"500 Internal Server Error", "last VPC list failure", "ready to use", "`vpc` null"} {
		if !strings.Contains(text, want) {
			t.Errorf("warning does not contain %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "first VPC list failure") {
		t.Errorf("warning retained an earlier list error instead of only the last one:\n%s", text)
	}
	if lists != 4 {
		t.Errorf("owned-VPC lists = %d, want three completed lists and one interrupted lookup", lists)
	}
}

func TestInstanceGroupReadDoesNotWaitForItsOwnedVPC(t *testing.T) {
	fake := startLifecycleFake(t)
	run := ownedVPCInstanceGroupRun(t, fake, "group-vpc-read-once", "mixed-cpu-gpu", time.Minute)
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

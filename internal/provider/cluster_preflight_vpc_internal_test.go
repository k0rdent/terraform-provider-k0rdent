package provider

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const (
	preflightVPCPath = "/v1/regions/test/projects/test/networking/vpcs"
	preflightVPCID   = "vpc-c1"
)

// Both runs start with an unmarked kept create. Only the lifecycle returned
// by preflight differs. The fourth VPC list is the first to contain the VPC.
func TestClusterPreflightVPC(t *testing.T) {
	t.Run("active at preflight", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { checkPreflightVPC(t, settledState) })
	})
	t.Run("still creating at preflight", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { checkPreflightVPC(t, creatingState) })
	})
}

type preflightVPCAPI struct {
	t               *testing.T
	preflight       string
	clusters, lists int
	reads           []string
}

func (a *preflightVPCAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		a.t.Errorf("unexpected write during recovery: %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
		return
	}
	switch r.URL.Path {
	case identityPath:
		a.clusters++
		body := keptPlatformBody()
		state := settledState
		if a.clusters == 1 || (a.clusters == 2 && a.preflight == creatingState) {
			creatingUnderItsCreate(body)
			state = creatingState
		}
		a.reads = append(a.reads, "cluster "+state)
		writeJSON(w, body)
	case preflightVPCPath:
		if uid := r.URL.Query().Get("clusterId"); uid != identityHeld {
			a.t.Errorf("VPC list filtered by %q, want cluster UID %q", uid, identityHeld)
		}
		a.lists++
		a.reads = append(a.reads, "list VPCs")
		rows := []any{}
		if a.lists >= 4 {
			rows = append(rows, map[string]any{"id": preflightVPCID, "state": settledState})
		}
		writeJSON(w, map[string]any{"vpcs": rows, "totalCount": len(rows)})
	case identityPath + "/ssh-access":
		writeTestJSON(a.t, w, http.StatusOK, []any{})
	default:
		writeJSON(w, map[string]any{"items": []any{}, "events": []any{}})
	}
}

func newPreflightVPCRun(t *testing.T, api *preflightVPCAPI) (*protocolRun, tftypes.Value, []byte) {
	t.Helper()
	provider := &ownedVPCWaitProvider{
		t: t, handler: api, window: time.Second, interval: time.Millisecond,
		aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))},
	}
	run := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, map[string]tftypes.Value{
		"id": str("c1"), "cluster_type": str("/v1/regions/test/compute/cluster-types/test"),
		nameDisplayName: str("old"), nameNodePool: workersValue(1), onCreateTimeoutAttribute: str(createTimeoutKeeps),
	}, map[string]string{"create": "5s", "update": "5s", "delete": "5s"}, provider)
	prior := withValues(t, run.config.Copy(), map[string]tftypes.Value{
		nameRegion: str("test"), nameProject: str("test"), "uid": str(identityHeld), nameState: str(creatingState),
	})
	private := memPrivate{}
	if ds := recordUID(t.Context(), private, identityHeld); ds.HasError() {
		t.Fatal(ds)
	}
	record := createRecord{UID: identityHeld, Execution: pendingExecution}
	if ds := record.save(t.Context(), private); ds.HasError() {
		t.Fatal(ds)
	}
	raw, err := json.Marshal(private)
	if err != nil {
		t.Fatal(err)
	}
	fresh, proof := run.read(prior, raw)
	if stateOf(t, fresh) != creatingState || ownedVPCFromState(t, fresh) != nil || r3Marker(t, proof) {
		t.Fatal("expected a creating cluster without a VPC or a private wait marker")
	}
	return run, fresh, proof
}

func checkPreflightVPC(t *testing.T, preflight string) {
	t.Helper()
	api := &preflightVPCAPI{t: t, preflight: preflight}
	run, prior, proof := newPreflightVPCRun(t, api)
	plan := run.plan(prior, proof)
	if len(plan.replace) != 0 || plan.state.Equal(prior) || !onlyResume(plan.state, prior) || r3Marker(t, plan.private) {
		t.Fatal("expected an in-place wait without edits or a private wait marker")
	}
	api.checkReads(t, "cluster creating", "list VPCs")
	api.reads = nil
	got := run.apply(t.Context(), prior, plan)
	if len(got.diags) != 0 {
		t.Fatalf("unexpected recovery diagnostics: %s", protoDiagText(got.diags))
	}
	if stateOf(t, got.state) != settledState || r3Marker(t, got.private) {
		t.Fatal("recovery didn't settle the original cluster")
	}
	checkResumeDisplayIdentity(t, got)
	conforms(t, plan.state, got.state)
	if preflight == settledState {
		api.checkReads(t, "cluster active", "list VPCs", "cluster active", "list VPCs")
		if vpc := ownedVPCFromState(t, got.state); vpc != nil {
			t.Fatalf("confirmation returned the later VPC %q", *vpc)
		}
		api.reads = nil
		fresh, _ := run.read(got.state, got.private)
		api.checkReads(t, "cluster active", "list VPCs")
		checkPreflightVPCVisible(t, fresh)
		return
	}
	// A genuine create wait polls the cluster before readback. Only readback
	// should retry the empty VPC list within the configured window.
	api.checkReads(t, "cluster creating", "list VPCs", "cluster active", "cluster active", "list VPCs", "list VPCs")
	checkPreflightVPCVisible(t, got.state)
}

func (a *preflightVPCAPI) checkReads(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(a.reads, want) {
		t.Fatalf("reads = %q, want %q", a.reads, want)
	}
}

func checkPreflightVPCVisible(t *testing.T, state tftypes.Value) {
	t.Helper()
	if got := recoveryValue(t, state, "vpc"); !got.Equal(str(preflightVPCID)) {
		t.Errorf("vpc = %s, want %q", got, preflightVPCID)
	}
}

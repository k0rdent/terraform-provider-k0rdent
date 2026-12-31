package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/google/uuid"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const upgradeTypeRef = "/v1/regions/test/compute/cluster-types/gpu"

func ver(n int) string    { return fmt.Sprintf("aaaaaaaa-0000-4000-8000-%012d", n) }
func verRef(n int) string { return upgradeTypeRef + "/versions/" + ver(n) }

// upgradeAPI is a cluster with a version history: v1, v2 available, v3 draft,
// v4 and v5 available. The workers pool allows 1 to 8 nodes unless bounds says
// otherwise for a version. Like the platform, it checks a scale against the
// bound version's bounds and an upgrade against the target's.
type upgradeAPI struct {
	mu        sync.Mutex
	bound     int
	target    int
	execution string
	state     string
	reads     int // reads while updating; the cluster settles on the second
	workers   int
	bounds    map[int][2]int  // min and max of the workers pool at a version
	gpuPool   bool            // the catalog includes a second pool with a zero default
	bmaas     map[int]bool    // versions with no Kubernetes configuration
	failInto  int             // an upgrade into this version settles failed
	refuse    map[int]int     // status to answer an upgrade into this version with
	bare404   *notFoundAnswer // when set, a refused 404 is answered with this instead
	calls     []string        // "upgrade N" and "scale N", in order
	// trackScales gives an accepted scale an execution ID in its answer.
	trackScales bool

	goneAtRead int    // the cluster read with this number, from 1, and every later one answer 404
	stuck      bool   // an accepted upgrade settles `active` without moving the version
	origin     string // prefixed to the clusterType the cluster read reports
	clusterGET int
	lists      int // version list reads so far

	events eventLog // the runtime event log, served a page at a time

	versionStatus map[int]int // status to answer a read of this version with
	versionGETs   int
	// versionFailsOnceUpgrading answers every version read with a 500 from
	// the first accepted upgrade on.
	versionFailsOnceUpgrading bool
	upgrading                 bool

	// ceiling is the storage ceiling in GiB the cluster declares, 0 for
	// none. busyRaises is how many storage raises are refused with the
	// reason-less 409 a cluster that isn't `active` answers, each one
	// leaving the cluster `updating` for the next read to settle.
	ceiling    int
	busyRaises int
	// busyRaiseBody is the body of each of those refusals, the reason-less
	// one when empty.
	busyRaiseBody string

	// settlingScales is how many scales of an `active` cluster are refused
	// with settlingScaleBody first, as while its quota accounting settles.
	settlingScales    int
	settlingScaleBody string
	// busyScales is how many scales find the cluster `updating` and are
	// refused with a bare 409, as when another scale lands just before.
	busyScales int

	// busyUpgrades is how many upgrades find that another run started an
	// operation on the cluster just before them: each is refused with the
	// 409 a cluster that isn't `active` answers, and leaves the cluster
	// `updating` for the reads to settle. With othersUpgrade, that operation
	// is the same upgrade, to the version asked for. With busyForever it
	// never settles.
	busyUpgrades  int
	othersUpgrade bool
	busyForever   bool

	// uidAt, when set, is the UID cluster read n, from 1, answers.
	uidAt func(n int) string
	// forbiddenAfterWrite answers every cluster read after the first upgrade
	// or scale with a 403.
	forbiddenAfterWrite bool
	omitPoolsAt         int
	decorateRead        func(bound int, body map[string]any)
	// decorateVersion, when set, edits the read of version n before it's sent.
	decorateVersion func(n int, body map[string]any)
}

func k8sAt(n int) string { return fmt.Sprintf("v1.3%d.0+k0s.0", n) }

var upgradeStatuses = map[int]string{1: "available", 2: "available", 3: "draft", 4: "available", 5: "available"}

func (a *upgradeAPI) boundsAt(n int) (int, int) {
	if b, ok := a.bounds[n]; ok {
		return b[0], b[1]
	}
	return 1, 8
}

func (a *upgradeAPI) fits(n, count int) bool {
	lo, hi := a.boundsAt(n)
	return count >= lo && count <= hi
}

func refuseWith(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"message":"refused","requestId":"req-upgrade-1"}}`, status)
}

func versionIndex(id string) int {
	for i := 1; i <= 5; i++ {
		if id == ver(i) {
			return i
		}
	}
	return 0
}

func (a *upgradeAPI) operation() map[string]any {
	status := "succeeded"
	switch a.state {
	case "updating":
		status = "running"
	case "failed":
		status = "failed"
	}
	return map[string]any{"executionId": a.execution, "status": status}
}

func (a *upgradeAPI) serve(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(a.handler(t))
	t.Cleanup(server.Close)
	return server
}

func (a *upgradeAPI) handler(t *testing.T) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/regions/{r}/compute/cluster-types/gpu/versions", func(w http.ResponseWriter, _ *http.Request) {
		var versions []any
		for n := 1; n <= 5; n++ {
			versions = append(versions, map[string]any{
				"versionId": ver(n), "version": n, "status": upgradeStatuses[n], "displayName": fmt.Sprint("v", n),
			})
		}
		a.mu.Lock()
		a.lists++
		a.mu.Unlock()
		writeJSON(w, map[string]any{"versions": versions})
	})
	mux.HandleFunc("GET /v1/regions/{r}/compute/cluster-types/gpu/versions/{v}", func(w http.ResponseWriter, r *http.Request) {
		n := versionIndex(r.PathValue("v"))
		a.mu.Lock()
		a.versionGETs++
		failing := a.versionFailsOnceUpgrading && a.upgrading
		a.mu.Unlock()
		if failing {
			writeTestError(t, w, http.StatusInternalServerError, "the cluster type store is unavailable")
			return
		}
		if status, ok := a.versionStatus[n]; ok {
			writeTestError(t, w, status, "refused")
			return
		}
		lo, hi := a.boundsAt(n)
		pools := []any{map[string]any{"id": "workers", "role": "worker", "nodeCountMin": lo, "nodeCountMax": hi}}
		if a.gpuPool {
			pools = append(pools, map[string]any{"id": "gpu", "role": "worker", "nodeCountDefault": 0})
		}
		body := map[string]any{"id": "gpu", "version": n, "nodePools": pools}
		if !a.bmaas[n] {
			body["k8s"] = map[string]any{"clusterTemplateName": "t", "clusterTemplateVersion": "v", "k0sVersion": k8sAt(n)}
		}
		if a.decorateVersion != nil {
			a.decorateVersion(n, body)
		}
		writeJSON(w, body)
	})
	mux.HandleFunc("GET /v1/regions/{r}/projects/{p}/compute/clusters/{id}", func(w http.ResponseWriter, _ *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.clusterGET++; a.goneAtRead != 0 && a.clusterGET >= a.goneAtRead {
			writeTestError(t, w, http.StatusNotFound, "not found")
			return
		}
		if a.forbiddenAfterWrite && len(a.calls) > 0 {
			writeTestError(t, w, http.StatusForbidden, "refused")
			return
		}
		if a.state == "updating" && !a.busyForever {
			if a.reads++; a.reads >= 2 {
				a.state, a.reads = "active", 0
				if a.target != 0 {
					switch {
					case a.target == a.failInto:
						a.state = "failed"
					case a.stuck:
						// Settles where it was.
					default:
						a.bound = a.target
					}
					a.target = 0
				}
			}
		}
		body := map[string]any{
			"id": "c1", "uid": identityHeld, "clusterType": a.origin + verRef(a.bound), "state": a.state,
		}
		if a.bound != a.omitPoolsAt {
			body["nodePools"] = []any{map[string]any{"id": "workers", "nodeCount": a.workers}}
		}
		if a.state == "failed" {
			body["stateMessage"] = "the upgrade did not reconcile"
		}
		if a.uidAt != nil {
			body["uid"] = a.uidAt(a.clusterGET)
		}
		if a.ceiling > 0 {
			body["storage"] = map[string]any{"ceilingGiB": a.ceiling}
		}
		if a.execution != "" {
			body["operation"] = a.operation()
		}
		if a.decorateRead != nil {
			a.decorateRead(a.bound, body)
		}
		writeJSON(w, body)
	})
	mux.HandleFunc("PATCH /v1/regions/{r}/projects/{p}/compute/clusters/{id}", func(w http.ResponseWriter, r *http.Request) {
		var req k0rdent.ClusterUpdateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("update body: %v", err)
			return
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if req.Storage == nil {
			a.calls = append(a.calls, "update")
			writeJSON(w, map[string]any{"id": "c1", "clusterType": verRef(a.bound), "state": a.state})
			return
		}
		n := int(req.Storage.CeilingGiB)
		a.calls = append(a.calls, fmt.Sprint("storage ", n))
		switch {
		case req.SecurityGroups != nil:
			refuseWith(w, http.StatusUnprocessableEntity)
		case n < a.ceiling:
			refuseWith(w, http.StatusUnprocessableEntity)
		case a.busyRaises > 0 || a.state != "active":
			// The contract's reason-less 409 for a raise on a cluster that
			// isn't active.
			if a.busyRaises > 0 {
				a.busyRaises--
				a.state = "updating"
				if a.busyRaiseBody != "" {
					refuse(t, w, a.busyRaiseBody)
					return
				}
			}
			refuseWith(w, http.StatusConflict)
		default:
			a.ceiling = n
			writeJSON(w, map[string]any{"id": "c1", "clusterType": verRef(a.bound), "state": a.state,
				"storage": map[string]any{"ceilingGiB": n}})
		}
	})
	mux.HandleFunc("POST /v1/regions/{r}/projects/{p}/compute/clusters/{id}/upgrade", func(w http.ResponseWriter, r *http.Request) {
		var req k0rdent.UpgradeClusterRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ClusterTypeVersionId == nil {
			t.Errorf("an upgrade must name its version: %v", err)
			return
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		n := versionIndex(req.ClusterTypeVersionId.String())
		a.calls = append(a.calls, fmt.Sprint("upgrade ", n))
		status, refused := a.refuse[n]
		if a.busyUpgrades > 0 && a.state == "active" {
			a.busyUpgrades--
			a.state = "updating"
			if a.othersUpgrade {
				a.target = n
			}
		}
		switch {
		case refused:
		case a.state != "active":
			status = http.StatusConflict
		case !a.fits(n, a.workers) || a.bmaas[n]:
			status = http.StatusUnprocessableEntity
		default:
			a.state, a.target, a.upgrading = "updating", n, true
			a.execution = fmt.Sprintf("upgrade-%d", len(a.calls))
			writeJSON(w, map[string]any{"id": "c1", "clusterType": verRef(a.bound), "state": a.state, "operation": a.operation()})
			return
		}
		if status == http.StatusNotFound && a.bare404 != nil {
			a.bare404.write(t, w)
			return
		}
		refuseWith(w, status)
	})
	mux.HandleFunc("POST /v1/regions/{r}/projects/{p}/compute/clusters/{id}/scale", func(w http.ResponseWriter, r *http.Request) {
		var req k0rdent.ClusterScaleRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.NodePools) != 1 {
			t.Errorf("scale body: %v", err)
			return
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		n := req.NodePools[0].NodeCount
		a.calls = append(a.calls, fmt.Sprint("scale ", n))
		if a.busyScales > 0 {
			a.busyScales--
			a.state = "updating"
		}
		switch {
		case a.state != "active":
			refuseWith(w, http.StatusConflict)
		case a.settlingScales > 0:
			a.settlingScales--
			refuse(t, w, a.settlingScaleBody)
		case !a.fits(a.bound, n):
			refuseWith(w, http.StatusUnprocessableEntity)
		default:
			a.workers, a.state = n, "updating"
			answer := map[string]any{"id": "c1", "clusterType": verRef(a.bound), "state": a.state}
			if a.trackScales {
				a.execution = fmt.Sprint("scale-", len(a.calls))
				answer["operation"] = a.operation()
			}
			writeJSON(w, answer)
		}
	})
	mux.HandleFunc("GET /v1/regions/{r}/projects/{p}/compute/clusters/{id}/runtime/events", a.events.serve(t))
	// A read that reports a UID looks up the cluster's VPC by it.
	mux.HandleFunc("GET /v1/regions/{r}/projects/{p}/networking/vpcs", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"items": []any{}})
	})
	return mux
}

func workersValue(n int) tftypes.Value {
	obj := clusterPoolTFType()
	return tftypes.NewValue(tftypes.Map{ElementType: obj}, map[string]tftypes.Value{
		"workers": clusterPoolTFValue(n),
	})
}

func clusterValues(clusterType, resolved string, workers int, state string) map[string]tftypes.Value {
	v := map[string]tftypes.Value{
		"id": str("c1"), "region": str("test"), "project": str("test"),
		"cluster_type": str(clusterType), "node_pool": workersValue(workers),
	}
	if resolved != "" {
		v["cluster_type_resolved"] = str(resolved)
	} else if state == "" {
		// As in markClusterVersionUnknown, the upgrade will resolve the binding.
		v["cluster_type_resolved"] = unknownString
		v["kubernetes_version"] = unknownString
	}
	if state != "" {
		v["state"] = str(state)
		v["uid"] = str(identityHeld)
	}
	return v
}

// runUpgrade applies a plan that moves the cluster from its bound version to
// target, and optionally to another worker count.
func runUpgrade(t *testing.T, api *upgradeAPI, target, workers int) resource.UpdateResponse {
	t.Helper()
	server := api.serve(t)
	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Minute))
	prior := clusterValues(verRef(api.bound), verRef(api.bound), api.workers, api.state)
	stateRaw, s := testValue(t, r, prior)
	planRaw, _ := testValue(t, r, clusterValues(verRef(target), "", workers, ""))
	resp := resource.UpdateResponse{State: tfsdk.State{Raw: planRaw, Schema: s.Schema}}
	r.Update(context.Background(), resource.UpdateRequest{
		State: tfsdk.State{Raw: stateRaw, Schema: s.Schema},
		Plan:  tfsdk.Plan{Raw: planRaw, Schema: s.Schema},
	}, &resp)
	return resp
}

func stateAttr(t *testing.T, s tfsdk.State, name string) string {
	t.Helper()
	var v types.String
	if d := s.GetAttribute(context.Background(), path.Root(name), &v); d.HasError() {
		t.Fatalf("read %s: %v", name, d)
	}
	return v.ValueString()
}

func TestRefusedVersionPlanKeepsPoolMetadata(t *testing.T) {
	r := &clusterResource{}
	priorRaw, schema := testValue(t, r, clusterValues(verRef(1), verRef(1), 2, "failed"))
	plannedRaw, _ := testValue(t, r, clusterValues(verRef(2), verRef(1), 2, "failed"))
	prior := tfsdk.State{Raw: priorRaw, Schema: schema.Schema}
	resp := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Raw: plannedRaw, Schema: schema.Schema}}
	r.planVersionChange(t.Context(), resource.ModifyPlanRequest{State: prior}, &resp, clusterVersionIntent{})
	if resp.Diagnostics.HasError() || len(resp.Diagnostics.Warnings()) == 0 {
		t.Fatalf("want a warning for the refused version change: %v", resp.Diagnostics)
	}
	for _, name := range []string{nameLabels, nameEffectiveTaints} {
		var planned attr.Value
		if d := resp.Plan.GetAttribute(t.Context(), path.Root(nameNodePool).AtMapKey("workers").AtName(name), &planned); d.HasError() {
			t.Fatal(d)
		}
		if !planned.IsNull() {
			t.Errorf("%s = %v, want the null state records, which an upgrade keeps", name, planned)
		}
	}
}

func TestLegacyClusterPlansPoolMetadataWithoutRefresh(t *testing.T) {
	ctx := t.Context()
	r := &clusterResource{}
	priorValues := clusterValues(verRef(1), verRef(1), 2, "active")
	delete(priorValues, "uid")
	prior, schema := testValue(t, r, priorValues)
	plan := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Raw: prior, Schema: schema.Schema}}
	markClusterPoolMetadataUnknown(ctx, &plan)
	keepManagedPoolMetadata(ctx, tfsdk.State{Raw: prior, Schema: schema.Schema}, &plan)
	for _, name := range []string{nameLabels, nameEffectiveTaints} {
		var planned attr.Value
		if d := plan.Plan.GetAttribute(ctx, path.Root(nameNodePool).AtMapKey("workers").AtName(name), &planned); d.HasError() {
			t.Fatal(d)
		}
		if !planned.IsUnknown() {
			t.Errorf("old state without a UID pinned %s to %v", name, planned)
		}
	}
}

func TestUpgradePath(t *testing.T) {
	var versions []k0rdent.ClusterTypeVersion
	for n := 1; n <= 5; n++ {
		id := mustUUID(t, ver(n))
		seq := int32(n)
		versions = append(versions, k0rdent.ClusterTypeVersion{
			VersionId: &id, Version: &seq, Status: k0rdent.ClusterTypeVersionStatus(upgradeStatuses[n]),
		})
	}
	for _, tc := range []struct {
		name     string
		from, to int
		want     []int
		refusal  string
	}{
		{"one step", 1, 2, []int{2}, ""},
		{"over a draft", 1, 4, []int{2, 4}, ""},
		{"already there", 2, 2, nil, ""},
		{"backwards", 4, 2, nil, "names version 2, and state has the cluster on version 4. Upgrades are forward-only"},
		{"to a draft", 2, 3, nil, "draft"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps, refusal := indexUpgradeVersions(versions).path(ver(tc.from), ver(tc.to))
			var got []int
			for _, s := range steps {
				got = append(got, int(*s.Version))
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) || !strings.Contains(refusal, tc.refusal) || (tc.refusal == "") != (refusal == "") {
				t.Errorf("steps %v refusal %q, want %v %q", got, refusal, tc.want, tc.refusal)
			}
		})
	}
	if _, refusal := indexUpgradeVersions(versions).path(ver(1), "99999999-0000-4000-8000-000000000000"); !strings.Contains(refusal, "not a version") {
		t.Errorf("an unknown version: %q", refusal)
	}
	// State's version, which -refresh=false doesn't update, isn't called the platform's.
	if _, refusal := indexUpgradeVersions(versions).path("99999999-0000-4000-8000-000000000000", ver(1)); !strings.Contains(refusal, "State has the cluster bound to version id") {
		t.Errorf("an unknown bound version: %q", refusal)
	}
}

func TestScaleScheduleChecksBothCountsAtTheScaleStep(t *testing.T) {
	bounds := func(minimum, maximum int32) versionBounds {
		return versionBounds{pools: map[string]k0rdent.ClusterTypeNodePool{
			"workers": {NodeCountMin: &minimum, NodeCountMax: &maximum},
		}}
	}
	for _, tc := range []struct {
		name          string
		route         []versionBounds
		desired, step int
		ok            bool
	}{
		{"old size must reach the scale step", []versionBounds{bounds(0, 2), bounds(3, 5)}, 5, 0, false},
		{"scale after the last narrow version", []versionBounds{bounds(0, 6), bounds(0, 2), bounds(0, 6)}, 5, 2, true},
		{"unchanged size is already running on the bound version", []versionBounds{bounds(3, 5), bounds(0, 5)}, 2, 0, true},
		{"no route", nil, 5, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step, ok := earliestStep("workers", 2, tc.desired, tc.route)
			if step != tc.step || ok != tc.ok {
				t.Errorf("step %d, possible %v, want step %d, possible %v", step, ok, tc.step, tc.ok)
			}
		})
	}
}

// Each call names its version, so a version published mid-chain cannot
// redirect it, and the draft in between is skipped rather than stopped at.
func TestUpdateUpgradesOneVersionPerCall(t *testing.T) {
	api := &upgradeAPI{bound: 1, state: "active", workers: 2}
	resp := runUpgrade(t, api, 4, 2)
	if resp.Diagnostics.HasError() {
		t.Fatalf("update: %v", resp.Diagnostics.Errors())
	}
	if got := fmt.Sprint(api.calls); got != "[upgrade 2 upgrade 4]" {
		t.Errorf("calls = %s", got)
	}
	if got := stateAttr(t, resp.State, "cluster_type_resolved"); got != verRef(4) {
		t.Errorf("cluster_type_resolved = %s", got)
	}
}

// A step that fails stops the chain and leaves state at the version reached,
// so the next plan proposes the rest rather than pretending it landed.
func TestAFailedStepRecordsTheVersionReached(t *testing.T) {
	api := &upgradeAPI{bound: 2, state: "active", workers: 2, failInto: 5}
	resp := runUpgrade(t, api, 5, 2)
	if got := fmt.Sprint(api.calls); got != "[upgrade 4 upgrade 5]" {
		t.Errorf("calls = %s", got)
	}
	if !resp.Diagnostics.HasError() {
		t.Fatal("a failed upgrade reported success")
	}
	e := resp.Diagnostics.Errors()[0]
	for _, want := range []string{"failed at version 4", "does not retry", "Nothing was deleted", "did not reconcile"} {
		if !strings.Contains(e.Summary()+e.Detail(), want) {
			t.Errorf("diagnostic does not say %q:\n%s\n%s", want, e.Summary(), e.Detail())
		}
	}
	for _, attr := range []string{"cluster_type", "cluster_type_resolved"} {
		if got := stateAttr(t, resp.State, attr); got != verRef(4) {
			t.Errorf("%s = %s, want the version reached", attr, got)
		}
	}
	if got := stateAttr(t, resp.State, "state"); got != "failed" {
		t.Errorf("state = %s", got)
	}
}

func TestUpgradeRefusalsSayWhatToDo(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   *regexp.Regexp
	}{
		{"conflict", http.StatusConflict, regexp.MustCompile("only from `active`")},
		{"refused", http.StatusUnprocessableEntity, regexp.MustCompile("next available version")},
		{"not started", http.StatusGatewayTimeout, regexp.MustCompile("(?s)did not start.*Nothing was deleted")},
		{"withdrawn", http.StatusNotFound, regexp.MustCompile("does not find version 2")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &upgradeAPI{bound: 1, state: "active", workers: 2, refuse: map[int]int{2: tc.status}}
			resp := runUpgrade(t, api, 2, 2)
			if !resp.Diagnostics.HasError() {
				t.Fatal("a refused upgrade reported success")
			}
			e := resp.Diagnostics.Errors()[0]
			text := e.Summary() + "\n" + e.Detail()
			if !tc.want.MatchString(text) || !strings.Contains(text, "req-upgrade-1") {
				t.Errorf("diagnostic:\n%s", text)
			}
			if got := stateAttr(t, resp.State, "cluster_type"); got != verRef(1) {
				t.Errorf("cluster_type = %s, want the version still bound", got)
			}
		})
	}
}

// Only the service can say a version is missing. A 404 that never reached it
// says nothing about the version, so the diagnostic names what answered.
func TestAnUpgrade404FromOutsideTheServiceNamesWhatAnswered(t *testing.T) {
	for _, a := range notFoundAnswers {
		if a.gone {
			continue
		}
		t.Run(a.name, func(t *testing.T) {
			api := &upgradeAPI{bound: 1, state: "active", workers: 2,
				refuse: map[int]int{2: http.StatusNotFound}, bare404: &a}
			resp := runUpgrade(t, api, 2, 2)
			if !resp.Diagnostics.HasError() {
				t.Fatal("a refused upgrade reported success")
			}
			e := resp.Diagnostics.Errors()[0]
			text := e.Summary() + "\n" + e.Detail()
			if strings.Contains(text, "does not find version") {
				t.Errorf("a 404 from outside the service was read as the version missing:\n%s", text)
			}
			if !strings.Contains(text, a.answeredBy) {
				t.Errorf("the diagnostic does not say what answered (want %q):\n%s", a.answeredBy, text)
			}
			if got := stateAttr(t, resp.State, "cluster_type"); got != verRef(1) {
				t.Errorf("cluster_type = %s, want the version still bound", got)
			}
		})
	}
}

// A refusal part way through a chain must not claim nothing changed: the
// earlier step did. It names the version the cluster is at.
func TestARefusalMidChainNamesTheVersionReached(t *testing.T) {
	api := &upgradeAPI{bound: 1, state: "active", workers: 2, refuse: map[int]int{4: http.StatusConflict}}
	resp := runUpgrade(t, api, 4, 2)
	// A 409 from a cluster that reads `active` is sent once more, since it may
	// have settled between the refusal and the read. See afterRefusedUpgrade.
	if got := fmt.Sprint(api.calls); got != "[upgrade 2 upgrade 4 upgrade 4]" {
		t.Errorf("calls = %s", got)
	}
	if !resp.Diagnostics.HasError() {
		t.Fatal("a refused upgrade reported success")
	}
	e := resp.Diagnostics.Errors()[0]
	text := e.Summary() + "\n" + e.Detail()
	if strings.Contains(text, "Nothing was changed") || !strings.Contains(text, "at version 2") {
		t.Errorf("diagnostic:\n%s", text)
	}
	if got := stateAttr(t, resp.State, "cluster_type_resolved"); got != verRef(2) {
		t.Errorf("cluster_type_resolved = %s", got)
	}
}

// A scale is checked against the bound version and an upgrade against the
// target, on the counts already settled. So each pool change goes before the
// upgrade when its new count fits the bound version, and after it otherwise.
// All four ways a version can move a bound.
func TestEachPoolChangeGoesWhereTheBoundsAdmitIt(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		from, to, have, want int
		bounds               map[int][2]int
		calls                string
	}{
		{"max lowered", 1, 2, 6, 3, map[int][2]int{2: {1, 4}}, "[scale 3 upgrade 2]"},
		{"max raised", 2, 4, 4, 8, map[int][2]int{2: {1, 4}}, "[upgrade 4 scale 8]"},
		{"min raised", 1, 2, 2, 3, map[int][2]int{2: {3, 8}}, "[scale 3 upgrade 2]"},
		{"min lowered", 1, 2, 2, 1, map[int][2]int{1: {2, 8}}, "[upgrade 2 scale 1]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &upgradeAPI{bound: tc.from, state: "active", workers: tc.have, bounds: tc.bounds}
			if resp := runUpgrade(t, api, tc.to, tc.want); resp.Diagnostics.HasError() {
				t.Fatalf("update: %v", resp.Diagnostics.Errors())
			}
			if got := fmt.Sprint(api.calls); got != tc.calls {
				t.Errorf("calls = %s, want %s", got, tc.calls)
			}
		})
	}
}

// A count no order admits is refused before anything is sent, naming the
// pool and each version's bounds.
func TestACountNoOrderAdmitsIsRefusedBeforeAnyCall(t *testing.T) {
	api := &upgradeAPI{bound: 1, state: "active", workers: 6, bounds: map[int][2]int{2: {1, 4}}}
	resp := runUpgrade(t, api, 2, 6)
	if len(api.calls) != 0 {
		t.Errorf("calls = %v, want none", api.calls)
	}
	if !resp.Diagnostics.HasError() {
		t.Fatal("no refusal")
	}
	e := resp.Diagnostics.Errors()[0]
	if !regexp.MustCompile(`(?s)"workers".*version 2 allows 1 to 4`).MatchString(e.Detail()) {
		t.Errorf("diagnostic:\n%s\n%s", e.Summary(), e.Detail())
	}
}

// An apply that starts while the cluster is still settling waits for it
// rather than sending an upgrade the platform answers 409.
func TestAnUpgradeWaitsForABusyClusterFirst(t *testing.T) {
	api := &upgradeAPI{bound: 1, state: "updating", workers: 2}
	if resp := runUpgrade(t, api, 2, 2); resp.Diagnostics.HasError() {
		t.Fatalf("update: %v", resp.Diagnostics.Errors())
	}
	if got := fmt.Sprint(api.calls); got != "[upgrade 2]" {
		t.Errorf("calls = %s", got)
	}
}

// A saved pool with an unrecorded count uses the count the platform reports.
// An increase and a decrease must be sent in separate requests.
func TestScaleComparesWithThePlatformsCount(t *testing.T) {
	t.Run("unrecorded count", func(t *testing.T) { checkScaleComparesWithThePlatformsCount(t, true) })
	t.Run("absent from saved state", func(t *testing.T) { checkScaleComparesWithThePlatformsCount(t, false) })
}

func checkScaleComparesWithThePlatformsCount(t *testing.T, savedKey bool) {
	t.Helper()
	var mu sync.Mutex
	var sent []string
	counts := map[string]int{"workers": 2, "gpus": 1}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost {
			var payload json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("scale body: %v", err)
			}
			var req k0rdent.ClusterScaleRequest
			if err := json.Unmarshal(payload, &req); err != nil {
				t.Errorf("scale targets: %v", err)
			}
			sent = append(sent, string(payload))
			for _, pool := range req.NodePools {
				counts[pool.Id] = pool.NodeCount
			}
		}
		writeJSON(w, map[string]any{"id": "c1", "uid": identityHeld, "clusterType": upgradeTypeRef, "state": "active", "nodePools": []any{
			map[string]any{"id": "workers", "nodeCount": counts["workers"]},
			map[string]any{"id": "gpus", "nodeCount": counts["gpus"]},
		}})
	}))
	t.Cleanup(server.Close)

	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Minute))
	pools := func(workers, gpus tftypes.Value) tftypes.Value {
		return tftypes.NewValue(tftypes.Map{ElementType: clusterPoolTFType()}, map[string]tftypes.Value{
			"workers": workers, "gpus": gpus,
		})
	}
	base := func(p tftypes.Value) map[string]tftypes.Value {
		return map[string]tftypes.Value{
			"id": str("c1"), "region": str("test"), "project": str("test"),
			"cluster_type": str(upgradeTypeRef), "cluster_type_resolved": str(upgradeTypeRef), "node_pool": p,
		}
	}
	priorPools := map[string]tftypes.Value{"gpus": clusterPoolTFValue(1)}
	if savedKey {
		priorPools["workers"] = clusterPoolTFValueWithoutCount(t)
	}
	prior := base(tftypes.NewValue(tftypes.Map{ElementType: clusterPoolTFType()}, priorPools))
	prior["uid"] = str(identityHeld)
	stateRaw, s := testValue(t, r, prior)
	planRaw, _ := testValue(t, r, base(pools(clusterPoolTFValue(1), clusterPoolTFValue(3))))
	resp := resource.UpdateResponse{State: tfsdk.State{Raw: planRaw, Schema: s.Schema}}
	r.Update(context.Background(), resource.UpdateRequest{
		State: tfsdk.State{Raw: stateRaw, Schema: s.Schema},
		Plan:  tfsdk.Plan{Raw: planRaw, Schema: s.Schema},
	}, &resp)
	mu.Lock()
	defer mu.Unlock()
	if !savedKey {
		if got := diagText(resp.Diagnostics); !strings.Contains(got, `node pool "workers" has 2 nodes and the plan sets 1, which removes nodes`) || len(sent) != 0 {
			t.Fatalf("update: %s, scale requests %v, want stale plan and zero writes", got, sent)
		}
		return
	}
	if resp.Diagnostics.HasError() {
		t.Fatalf("update: %v", resp.Diagnostics.Errors())
	}
	want := []string{`{"nodePools":[{"id":"gpus","nodeCount":3}]}`, `{"nodePools":[{"id":"workers","nodeCount":1}]}`}
	if !slices.Equal(sent, want) {
		t.Errorf("scale requests = %v, want %v", sent, want)
	}
}

// planUpgrade runs ModifyPlan for a cluster bound to bound with two workers,
// configured at target, and returns the response.
func planUpgrade(t *testing.T, meta *Meta, bound, target, state string) resource.ModifyPlanResponse {
	t.Helper()
	return planWith(t, meta, clusterValues(bound, bound, 2, state), clusterValues(target, bound, 2, state))
}

func planWith(t *testing.T, meta *Meta, prior, planned map[string]tftypes.Value) resource.ModifyPlanResponse {
	t.Helper()
	r := withMeta(&clusterResource{}, meta)
	stateRaw, s := testValue(t, r, prior)
	planRaw, _ := testValue(t, r, planned)
	resp := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}}
	r.ModifyPlan(context.Background(), resource.ModifyPlanRequest{
		Config: tfsdk.Config{Raw: planRaw, Schema: s.Schema},
		Plan:   tfsdk.Plan{Raw: planRaw, Schema: s.Schema},
		State:  tfsdk.State{Raw: stateRaw, Schema: s.Schema},
	}, &resp)
	return resp
}

func resolvedIsUnknown(t *testing.T, resp resource.ModifyPlanResponse) bool {
	t.Helper()
	var v types.String
	if d := resp.Plan.GetAttribute(context.Background(), path.Root("cluster_type_resolved"), &v); d.HasError() {
		t.Fatalf("read plan: %v", d)
	}
	return v.IsUnknown()
}

func TestPlanSaysHowManyStepsAnUpgradeTakes(t *testing.T) {
	server := (&upgradeAPI{bound: 1, state: "active"}).serve(t)
	resp := planUpgrade(t, testClusterMeta(t, server.URL, time.Minute), verRef(1), verRef(4), "active")
	if resp.Diagnostics.HasError() || resp.RequiresReplace.Contains(path.Root("cluster_type")) {
		t.Fatalf("plan: %v replace=%v", resp.Diagnostics, resp.RequiresReplace)
	}
	if !hasWarning(resp.Diagnostics, "2 steps") {
		t.Errorf("no step count in %v", resp.Diagnostics)
	}
	if !resolvedIsUnknown(t, resp) {
		t.Error("cluster_type_resolved is planned known, so the apply would be inconsistent")
	}
}

func TestUpgradePlanWarnsAboutPoolCountOutsideFinalHopBounds(t *testing.T) {
	api := &upgradeAPI{bound: 1, state: "active", workers: 2, bounds: map[int][2]int{
		2: {1, 3},
		4: {1, 2},
	}}
	resp := planWith(t, testClusterMeta(t, api.serve(t).URL, time.Minute),
		clusterValues(verRef(1), verRef(1), 2, "active"), clusterValues(verRef(4), verRef(1), 3, "active"))
	warnings := resp.Diagnostics.Warnings()
	if resp.Diagnostics.HasError() || len(warnings) != 1 || !strings.Contains(warnings[0].Detail(), "workers") || !strings.Contains(warnings[0].Detail(), ver(4)) {
		t.Fatalf("expected only a pool count warning for the final hop: %v", resp.Diagnostics)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.calls) != 0 {
		t.Errorf("planning sent writes: %v", api.calls)
	}
}

// versionRefusals are the version changes a cluster can't take: the bound
// version, the configured one and the cluster's state, the API, and what the
// refusal says.
func versionRefusals() []struct {
	name, bound, target, state, want string
	api                              *upgradeAPI
} {
	later := &upgradeAPI{bound: 1, state: "active", workers: 2, bounds: map[int][2]int{4: {1, 1}}}
	bmaas := &upgradeAPI{bound: 1, state: "active", workers: 2, bmaas: map[int]bool{4: true}}
	return []struct {
		name, bound, target, state, want string
		api                              *upgradeAPI
	}{
		{"an earlier version", verRef(4), verRef(2), "active", "forward-only", &upgradeAPI{bound: 4, state: "active", workers: 2}},
		{"a draft", verRef(2), verRef(3), "active", "draft", &upgradeAPI{bound: 2, state: "active", workers: 2}},
		{"a version the ClusterType does not have", verRef(2), upgradeTypeRef + "/versions/99999999-0000-4000-8000-000000000000",
			"active", "not a version", &upgradeAPI{bound: 2, state: "active", workers: 2}},
		{"a failed cluster", verRef(2), verRef(4), "failed", "does not retry", &upgradeAPI{bound: 2, state: "failed", workers: 2}},
		{"a later step's bounds", verRef(1), verRef(5), "active", "version 4 allows 1 to 1", later},
		{"a BMaaS-only step", verRef(1), verRef(5), "active", "no Kubernetes configuration", bmaas},
	}
}

// A version change is made in place, so the plan only warns about one the
// apply refuses: `terraform destroy` refreshes with a normal plan first, and
// a refusal there would stop it too.
func TestPlanWarnsOfAVersionChangeTheApplyRefuses(t *testing.T) {
	for _, tc := range versionRefusals() {
		t.Run(tc.name, func(t *testing.T) {
			server := tc.api.serve(t)
			resp := planWith(t, testClusterMeta(t, server.URL, time.Minute),
				clusterValues(tc.bound, tc.bound, 2, tc.state), clusterValues(tc.target, tc.bound, 2, tc.state))
			if resp.Diagnostics.HasError() {
				t.Fatalf("the plan was refused: %s", detailOf(resp.Diagnostics))
			}
			// A failed cluster also gets on_failed's warning.
			var refusals []diag.Diagnostic
			for _, w := range resp.Diagnostics.Warnings() {
				if w.Summary() == versionRefusal {
					refusals = append(refusals, w)
				}
			}
			if len(refusals) != 1 {
				t.Fatalf("warnings = %v, want one refusal", resp.Diagnostics.Warnings())
			}
			w := refusals[0]
			if !strings.Contains(w.Detail(), tc.want) {
				t.Errorf("warning:\n%s\n%s", w.Summary(), w.Detail())
			}
			for _, want := range []string{"fails before it changes anything on this cluster", "`terraform destroy` isn't affected",
				fmt.Sprintf("%q, the version in state", tc.bound)} {
				if !strings.Contains(w.Detail(), want) {
					t.Errorf("the warning doesn't say %q:\n%s", want, w.Detail())
				}
			}
			saysKeep(t, "the warning", w.Detail(), tc.state == "failed")
			if strings.Contains(w.Detail(), "-refresh=false") {
				t.Errorf("the warning still offers -refresh=false:\n%s", w.Detail())
			}
			if !resolvedIsUnknown(t, resp) {
				t.Error("cluster_type_resolved is planned known")
			}
		})
	}
}

// The apply refuses each of them before it writes anything, so the node
// count, storage ceiling and name changes in the same plan don't land
// without the version change. The counts here are known only at apply for
// the bounds case: the plan above checked two workers, the apply three.
func TestApplyRefusesAVersionChangeBeforeAnyRequest(t *testing.T) {
	for _, tc := range versionRefusals() {
		t.Run(tc.name, func(t *testing.T) {
			tc.api.ceiling = 100
			server := tc.api.serve(t)
			r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Minute))
			prior := clusterValues(tc.bound, tc.bound, 2, tc.state)
			prior["storage_ceiling_gib"] = tftypes.NewValue(tftypes.Number, 100)
			prior["display_name"] = str("before")
			planned := clusterValues(tc.target, "", 3, "")
			planned["storage_ceiling_gib"] = tftypes.NewValue(tftypes.Number, 200)
			planned["display_name"] = str("after")
			stateRaw, s := testValue(t, r, prior)
			planRaw, _ := testValue(t, r, planned)
			resp := resource.UpdateResponse{State: tfsdk.State{Raw: stateRaw, Schema: s.Schema}}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			r.Update(ctx, resource.UpdateRequest{
				State: tfsdk.State{Raw: stateRaw, Schema: s.Schema},
				Plan:  tfsdk.Plan{Raw: planRaw, Schema: s.Schema},
			}, &resp)
			if got := fmt.Sprint(tc.api.calls); got != "[]" {
				t.Errorf("calls = %s, want none", got)
			}
			if !resp.Diagnostics.HasError() {
				t.Fatal("the apply wasn't refused")
			}
			e := resp.Diagnostics.Errors()[0]
			for _, want := range []string{tc.want, "This apply sent nothing that changes the cluster",
				fmt.Sprintf("%q, the version in state", tc.bound)} {
				if !strings.Contains(e.Detail(), want) {
					t.Errorf("the error doesn't say %q:\n%s\n%s", want, e.Summary(), e.Detail())
				}
			}
			saysKeep(t, "the error", e.Detail(), tc.state == "failed")
			if e.Summary() != versionRefusal {
				t.Errorf("summary = %q", e.Summary())
			}
		})
	}
}

// saysKeep checks that a refusal for a `failed` cluster an apply would wait
// for says to set on_failed too: with `cluster_type` set back alone, that
// apply waits and fails while the cluster stays `failed`.
func saysKeep(t *testing.T, what, detail string, want bool) {
	t.Helper()
	if got := strings.Contains(detail, "Set `on_failed = \"keep\"` too"); got != want {
		t.Errorf("%s says to set on_failed: %t, want %t:\n%s", what, got, want, detail)
	}
}

// A failed cluster already kept with `on_failed = "keep"` isn't waited for,
// so neither the plan's warning nor the apply's error asks for it again.
func TestAKeptFailedClusterIsNotAskedToKeepIt(t *testing.T) {
	api := &upgradeAPI{bound: 2, state: "failed", workers: 2}
	server := api.serve(t)
	meta := testClusterMeta(t, server.URL, time.Minute)
	prior := clusterValues(verRef(2), verRef(2), 2, "failed")
	planned := clusterValues(verRef(4), verRef(2), 2, "failed")
	planned["on_failed"] = str("keep")
	resp := planWith(t, meta, prior, planned)
	var refusal string
	for _, w := range resp.Diagnostics.Warnings() {
		if w.Summary() == versionRefusal {
			refusal = w.Detail()
		}
	}
	if refusal == "" {
		t.Fatalf("no refusal in %v", resp.Diagnostics)
	}
	saysKeep(t, "the warning", refusal, false)

	r := withMeta(&clusterResource{}, meta)
	stateRaw, s := testValue(t, r, prior)
	planRaw, _ := testValue(t, r, planned)
	update := resource.UpdateResponse{State: tfsdk.State{Raw: stateRaw, Schema: s.Schema}}
	r.Update(context.Background(), resource.UpdateRequest{
		State: tfsdk.State{Raw: stateRaw, Schema: s.Schema},
		Plan:  tfsdk.Plan{Raw: planRaw, Schema: s.Schema},
	}, &update)
	if !update.Diagnostics.HasError() || update.Diagnostics.Errors()[0].Summary() != versionRefusal {
		t.Fatalf("the apply wasn't refused: %v", update.Diagnostics)
	}
	saysKeep(t, "the error", update.Diagnostics.Errors()[0].Detail(), false)
}

// A cluster a cancel left `failed` isn't waited for, which the plan and the
// apply read from the private state the refresh wrote, so neither asks for
// `on_failed = "keep"`.
func TestACancelledFailedClusterIsNotAskedToKeepIt(t *testing.T) {
	api := &upgradeAPI{bound: 2, state: "failed", workers: 2}
	server := api.serve(t)
	meta := testClusterMeta(t, server.URL, time.Minute)
	r := withMeta(&clusterResource{}, meta)
	stateRaw, s := testValue(t, r, clusterValues(verRef(2), verRef(2), 2, "failed"))
	planRaw, _ := testValue(t, r, clusterValues(verRef(4), verRef(2), 2, "failed"))
	req := resource.ModifyPlanRequest{
		Config: tfsdk.Config{Raw: planRaw, Schema: s.Schema},
		Plan:   tfsdk.Plan{Raw: planRaw, Schema: s.Schema},
		State:  tfsdk.State{Raw: stateRaw, Schema: s.Schema},
	}
	freshPrivate(t, &req.Private, nil)
	if d := req.Private.SetKey(context.Background(), failedReadKey.name, []byte(`{"reason":"CANCELLED"}`)); d.HasError() {
		t.Fatal(d)
	}
	resp := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}, Private: req.Private}
	r.ModifyPlan(context.Background(), req, &resp)
	var refusal string
	for _, w := range resp.Diagnostics.Warnings() {
		if w.Summary() == versionRefusal {
			refusal = w.Detail()
		}
	}
	if refusal == "" {
		t.Fatalf("no refusal in %v", resp.Diagnostics)
	}
	saysKeep(t, "the warning", refusal, false)

	cr := withMeta(&clusterResource{}, meta)
	stateRaw, s = testValue(t, cr, clusterValues(verRef(2), verRef(2), 2, "failed"))
	planRaw, _ = testValue(t, cr, clusterValues(verRef(4), verRef(2), 2, "failed"))
	update := resource.UpdateResponse{State: tfsdk.State{Raw: stateRaw, Schema: s.Schema}}
	cr.Update(context.Background(), resource.UpdateRequest{
		State:   tfsdk.State{Raw: stateRaw, Schema: s.Schema},
		Plan:    tfsdk.Plan{Raw: planRaw, Schema: s.Schema},
		Private: req.Private,
	}, &update)
	if !update.Diagnostics.HasError() || update.Diagnostics.Errors()[0].Summary() != versionRefusal {
		t.Fatalf("the apply wasn't refused: %v", update.Diagnostics)
	}
	saysKeep(t, "the error", update.Diagnostics.Errors()[0].Detail(), false)
}

// The descriptions say what the apply does: a refused version change reads
// the cluster but changes nothing on it, and a `failed` cluster set back with
// `cluster_type` alone is waited for.
func TestVersionRefusalDescriptionsMatchTheApply(t *testing.T) {
	var s resource.SchemaResponse
	(&clusterResource{}).Schema(context.Background(), resource.SchemaRequest{}, &s)
	onFailed := s.Schema.Attributes[onFailedAttribute].GetMarkdownDescription()
	if !strings.Contains(onFailed, "changing the ClusterType version fails before apply changes the cluster") ||
		!strings.Contains(onFailed, "Set `cluster_type` back to the version in `cluster_type_resolved`") ||
		strings.Contains(onFailed, "sending nothing") {
		t.Errorf("on_failed's description:\n%s", onFailed)
	}
	clusterType := s.Schema.Attributes["cluster_type"].GetMarkdownDescription()
	if !strings.Contains(clusterType, "the one the refusal names. Set `on_failed = \"keep\"` too") {
		t.Errorf("cluster_type's description doesn't say to set on_failed:\n%s", clusterType)
	}
}

// Terraform still applies the resources that don't depend on a cluster whose
// version change is refused, so no text about the refusal may say otherwise.
func TestVersionRefusalTextsDoNotSayTheRestOfThePlanIsSkipped(t *testing.T) {
	var s resource.SchemaResponse
	(&clusterResource{}).Schema(context.Background(), resource.SchemaRequest{}, &s)
	for name, text := range map[string]string{
		"the plan's warning":         refusedAtApply(verRef(2), true),
		"the apply's error":          sentNothing(verRef(2), true),
		"cluster_type's description": s.Schema.Attributes["cluster_type"].GetMarkdownDescription(),
	} {
		for _, claim := range []string{"other changes", "none of"} {
			if strings.Contains(text, claim) {
				t.Errorf("%s says %q:\n%s", name, claim, text)
			}
		}
	}
}

// With no client to ask, the plan cannot know whether the version is later,
// so it plans the update and leaves the check to the apply.
func TestPlanDefersWithoutAClient(t *testing.T) {
	resp := planUpgrade(t, nil, verRef(1), verRef(4), "active")
	if resp.Diagnostics.HasError() {
		t.Fatalf("plan: %v", resp.Diagnostics)
	}
	if !resolvedIsUnknown(t, resp) {
		t.Error("cluster_type_resolved is planned known")
	}
}

// A cluster_type that is unknown at plan may name another version, so what
// the platform will report has to be unknown too. Planned known, it becomes
// unknown at apply and Terraform rejects the final plan as inconsistent.
func TestAnUnknownClusterTypePlansTheBindingUnknown(t *testing.T) {
	planned := clusterValues(verRef(1), verRef(1), 2, "active")
	planned["cluster_type"] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	resp := planWith(t, nil, clusterValues(verRef(1), verRef(1), 2, "active"), planned)
	if resp.Diagnostics.HasError() {
		t.Fatalf("plan: %v", resp.Diagnostics)
	}
	if !resolvedIsUnknown(t, resp) {
		t.Error("cluster_type_resolved is planned known")
	}
}

// One worker fits every step of a route whose later step allows one, so the
// route plans as an upgrade, with no refusal. With two it's refused, in
// versionRefusals.
func TestPlanAcceptsARouteEveryStepCanTake(t *testing.T) {
	server := (&upgradeAPI{bound: 1, state: "active", workers: 2, bounds: map[int][2]int{4: {1, 1}}}).serve(t)
	resp := planWith(t, testClusterMeta(t, server.URL, time.Minute),
		clusterValues(verRef(1), verRef(1), 2, "active"), clusterValues(verRef(4), verRef(1), 1, "active"))
	if resp.Diagnostics.HasError() || !hasWarning(resp.Diagnostics, "This plan upgrades the cluster") ||
		hasWarning(resp.Diagnostics, versionRefusal) {
		t.Errorf("plan: %v", resp.Diagnostics)
	}
}

func hasWarning(diags diag.Diagnostics, text string) bool {
	for _, d := range diags.Warnings() {
		if strings.Contains(d.Summary()+d.Detail(), text) {
			return true
		}
	}
	return false
}

func mustUUID(t *testing.T, s string) openapi_types.UUID {
	t.Helper()
	id, err := uuid.Parse(s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return id
}

func runUpgradeWithin(t *testing.T, api *upgradeAPI, target, workers int, timeout time.Duration) resource.UpdateResponse {
	t.Helper()
	server := api.serve(t)
	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, timeout))
	// A wait that never settles polls until its timeout, and at 1µs it
	// would spin a CPU for all of it.
	r.meta.Wait.Interval = 10 * time.Millisecond
	prior := clusterValues(verRef(api.bound), verRef(api.bound), api.workers, api.state)
	stateRaw, s := testValue(t, r, prior)
	planRaw, _ := testValue(t, r, clusterValues(verRef(target), "", workers, ""))
	resp := resource.UpdateResponse{State: tfsdk.State{Raw: planRaw, Schema: s.Schema}}
	r.Update(context.Background(), resource.UpdateRequest{
		State: tfsdk.State{Raw: stateRaw, Schema: s.Schema},
		Plan:  tfsdk.Plan{Raw: planRaw, Schema: s.Schema},
	}, &resp)
	return resp
}

// Another run starts an operation on the cluster between this upgrade's
// settle and its step, and the platform refuses the step with 409. The
// upgrade waits for that operation to finish and takes the step, however
// many times it happens, within the update timeout.
func TestAnUpgradeWaitsOutAnotherRunsOperation(t *testing.T) {
	for _, tc := range []struct {
		busy  int
		calls string
	}{
		{1, "[upgrade 2 upgrade 2]"},
		{3, "[upgrade 2 upgrade 2 upgrade 2 upgrade 2]"},
	} {
		api := &upgradeAPI{bound: 1, state: "active", workers: 2, busyUpgrades: tc.busy}
		resp := runUpgrade(t, api, 2, 2)
		if resp.Diagnostics.HasError() {
			t.Fatalf("%d busy: upgrade: %v", tc.busy, resp.Diagnostics.Errors())
		}
		if got := fmt.Sprint(api.calls); got != tc.calls {
			t.Errorf("%d busy: calls = %s, want %s", tc.busy, got, tc.calls)
		}
		if got := stateAttr(t, resp.State, "cluster_type_resolved"); got != verRef(2) {
			t.Errorf("%d busy: cluster_type_resolved = %s, want version 2", tc.busy, got)
		}
	}
}

// The operation another run started was the same upgrade. Once it lands the
// cluster is already where the plan asked, so the step isn't sent again.
func TestAnUpgradeAnotherRunMadeIsNotMadeTwice(t *testing.T) {
	api := &upgradeAPI{bound: 1, state: "active", workers: 2, busyUpgrades: 1, othersUpgrade: true}
	resp := runUpgrade(t, api, 2, 2)
	if resp.Diagnostics.HasError() {
		t.Fatalf("upgrade: %v", resp.Diagnostics.Errors())
	}
	if got := fmt.Sprint(api.calls); got != "[upgrade 2]" {
		t.Errorf("calls = %s, want only the refused step", got)
	}
	if got := stateAttr(t, resp.State, "cluster_type_resolved"); got != verRef(2) {
		t.Errorf("cluster_type_resolved = %s, want version 2", got)
	}
}

// An operation that outlasts the update timeout is reported with the
// platform's refusal, what the upgrade waited for, and that this step changed
// nothing.
func TestAnUpgradeReportsAnOperationThatOutlastsIt(t *testing.T) {
	api := &upgradeAPI{bound: 1, state: "active", workers: 2, busyUpgrades: 1, busyForever: true}
	resp := runUpgradeWithin(t, api, 2, 2, 2*time.Second)
	if !resp.Diagnostics.HasError() {
		t.Fatal("an upgrade that never got through reported success")
	}
	if got := fmt.Sprint(api.calls); got != "[upgrade 2]" {
		t.Errorf("calls = %s, want the one refused step", got)
	}
	e := resp.Diagnostics.Errors()[0]
	text := e.Summary() + "\n" + e.Detail()
	for _, want := range []string{"409", "req-upgrade-1", "updating", "version 1", "timeouts.update"} {
		if !strings.Contains(text, want) {
			t.Errorf("diagnostic does not say %q:\n%s", want, text)
		}
	}
}

// An upgrade's or a scale's wait that fails on a read says the request was sent.
func TestUpgradeAndScaleWaitErrorsSayWhatWasSent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		target, workers int
		want            string
	}{
		{"upgrade", 2, 2, "The upgrade request was sent. Nothing more was written."},
		{"scale", 1, 3, "The scale request was sent. Nothing more was written."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			api := &upgradeAPI{bound: 1, state: "active", workers: 2, forbiddenAfterWrite: true}
			resp := runUpgrade(t, api, tc.target, tc.workers)
			text := strings.Join(strings.Fields(diagText(resp.Diagnostics)), " ")
			if len(api.calls) != 1 || !resp.Diagnostics.HasError() || strings.Count(text, tc.want) != 1 {
				t.Errorf("calls %v, diagnostics:\n%s", api.calls, text)
			}
		})
	}
}

func clusterWriteContext(ctx context.Context, h heldCluster) context.Context {
	u := &clusterUpdate{h: h}
	return u.permit(ctx, &objectPin{target: h.target, id: h.id, uid: h.uid})
}

// Every upgrade read that records state, drives the next write or decides a
// resend requires the held UID, read after read. Read 1 is the preflight wait,
// and read 2 drives the step. The gate reads third. A refused step records read 4.
// A 409 reads the cluster before sending the step again.
type upgradeIdentityCase struct {
	name    string
	refuse  int
	otherAt int
	upgrade int
}

func TestUpgradeReadsRequireTheHeldUID(t *testing.T) {
	t.Parallel()
	const held, other = "00000000-0000-4000-8000-000000000009", "00000000-0000-4000-8000-000000000123"
	for _, tc := range []upgradeIdentityCase{
		{"pass", 0, 2, 0},
		{"reached", http.StatusNotFound, 4, 1},
		{"refused", http.StatusConflict, 4, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkUpgradeReadIdentity(t, tc, held, other)
		})
	}
}

func checkUpgradeReadIdentity(t *testing.T, tc upgradeIdentityCase, held, other string) {
	t.Parallel()
	api := &upgradeAPI{bound: 1, state: "active", workers: 2, uidAt: func(n int) string {
		if n >= tc.otherAt {
			return other
		}
		return held
	}}
	if tc.refuse != 0 {
		api.refuse = map[int]int{2: tc.refuse}
	}
	server := api.serve(t)
	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Minute))
	stateRaw, s := testValue(t, r, clusterValues(verRef(1), verRef(1), 2, "active"))
	planRaw, _ := testValue(t, r, clusterValues(verRef(2), "", 2, ""))
	var plan clusterModel
	if d := (tfsdk.Plan{Raw: planRaw, Schema: s.Schema}).Get(context.Background(), &plan); d.HasError() {
		t.Fatal(d)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st := tfsdk.State{Raw: stateRaw, Schema: s.Schema}
	diags := r.upgrade(clusterWriteContext(ctx, heldTestCluster(r, held)), clusterRecording{h: heldTestCluster(r, held), plan: plan, state: &st, private: memPrivate{}}, nil, nil)
	var recorded clusterModel
	if d := st.Get(context.Background(), &recorded); d.HasError() {
		t.Fatal(d)
	}
	upgrades := 0
	for _, c := range api.calls {
		if strings.HasPrefix(c, "upgrade") {
			upgrades++
		}
	}
	if upgrades != tc.upgrade || recorded.UID.ValueString() == other ||
		(tc.name == "pass") != strings.Contains(diagText(diags), "Could not confirm the cluster's identity") {
		t.Errorf("calls %v, recorded UID %s, diagnostics:\n%s\nwant %d upgrade requests, no other UID recorded and an error",
			api.calls, recorded.UID, diagText(diags), tc.upgrade)
	}
}

// The scale failed before the version change. If its observation cannot be
// projected, the upgrade's fallback read must still record the kept nodes.
func TestUpgradeRecordsTheScaleAfterAVPCLookupFails(t *testing.T) {
	t.Parallel()
	var lookups atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodPost:
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"id": "c1", "state": "updating",
				"operation": map[string]string{"executionId": "scale-1", "status": "running"},
			})
		case strings.HasSuffix(req.URL.Path, "/networking/vpcs"):
			if lookups.Add(1) == 1 {
				writeTestJSON(t, w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": 400, "message": "VPC lookup failed"}})
				return
			}
			writeTestJSON(t, w, http.StatusOK, map[string]any{"vpcs": []any{}, "totalCount": 0})
		case strings.HasSuffix(req.URL.Path, "/runtime/events"):
			writeTestJSON(t, w, http.StatusOK, map[string]any{"events": []any{}})
		default:
			reply := map[string]any{
				"id": "c1", "uid": identityHeld, "state": "active",
				"operation": map[string]string{"executionId": "scale-1", "status": "failed", "reason": "TIMEOUT"},
				"nodePools": []map[string]any{{"id": "workers", "nodeCount": 2}},
			}
			if lookups.Load() > 0 {
				reply["displayName"] = "after fallback"
			}
			writeTestJSON(t, w, http.StatusOK, reply)
		}
	}))
	t.Cleanup(server.Close)
	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Minute))
	prior, schema := testValue(t, r, clusterValues(verRef(1), verRef(1), 1, "active"))
	raw, _ := testValue(t, r, clusterValues(verRef(2), "", 3, ""))
	var plan clusterModel
	if d := (tfsdk.Plan{Raw: raw, Schema: schema.Schema}).Get(t.Context(), &plan); d.HasError() {
		t.Fatal(d)
	}
	st := tfsdk.State{Raw: prior, Schema: schema.Schema}
	step := upgradeStepPlan{
		at:        map[string]int{"workers": 0},
		have:      map[string]int{"workers": 1},
		wantPools: map[string]int{"workers": 3},
	}
	h := heldTestCluster(r, identityHeld)
	ctx := clusterWriteContext(t.Context(), h)
	var diags diag.Diagnostics
	reached, again := r.takeStep(ctx, clusterRecording{h: h, plan: plan, state: &st, private: memPrivate{}}, step, &upgradeBusy{}, &diags)
	if text := diagText(diags); reached != "" || again || len(diags.Errors()) != 2 || !strings.Contains(text, "TIMEOUT") || !strings.Contains(text, "VPC lookup failed") {
		t.Fatalf("want the upgrade to stop with both errors, got %q, %v: %s", reached, again, text)
	}
	var workers types.Int64
	if d := st.GetAttribute(t.Context(), path.Root(nameNodePool).AtMapKey("workers").AtName(nameNodeCount), &workers); d.HasError() {
		t.Fatal(d)
	}
	if workers.ValueInt64() != 2 {
		t.Errorf("workers after fallback = %v, want 2", workers)
	}
	if got := stateAttr(t, st, "display_name"); got != "after fallback" {
		t.Errorf("state did not record the fallback read, display_name = %q", got)
	}
}

// An upgrade or a scale whose poll then reads another UID says it was sent.
func TestUpgradeAndScaleRefusalsSayWhatWasSent(t *testing.T) {
	t.Parallel()
	const held, other = "00000000-0000-4000-8000-000000000009", "00000000-0000-4000-8000-000000000123"
	t.Run("upgrade", func(t *testing.T) {
		t.Parallel()
		// Read 1 is the preflight wait, read 2 the pass, read 3 the gate, read 4 the poll after the upgrade.
		api := &upgradeAPI{bound: 1, state: "active", workers: 2, uidAt: func(n int) string {
			return map[bool]string{true: other, false: held}[n >= 4]
		}}
		r := withMeta(&clusterResource{}, testClusterMeta(t, api.serve(t).URL, time.Minute))
		stateRaw, s := testValue(t, r, clusterValues(verRef(1), verRef(1), 2, "active"))
		planRaw, _ := testValue(t, r, clusterValues(verRef(2), "", 2, ""))
		var plan clusterModel
		if d := (tfsdk.Plan{Raw: planRaw, Schema: s.Schema}).Get(context.Background(), &plan); d.HasError() {
			t.Fatal(d)
		}
		st := tfsdk.State{Raw: stateRaw, Schema: s.Schema}
		diags := r.upgrade(clusterWriteContext(trackSent(context.Background()), heldTestCluster(r, held)), clusterRecording{h: heldTestCluster(r, held), plan: plan, state: &st, private: memPrivate{}}, nil, nil)
		if text := strings.Join(strings.Fields(diagText(diags)), " "); !strings.Contains(text, "The upgrade request was sent. Nothing more was written.") {
			t.Errorf("calls %v, diagnostics:\n%s", api.calls, text)
		}
	})
	t.Run("scale", func(t *testing.T) {
		t.Parallel()
		api := &upgradeAPI{bound: 1, state: "active", workers: 2, uidAt: func(n int) string {
			if n == 1 {
				return held
			}
			return other
		}}
		r := withMeta(&clusterResource{}, testClusterMeta(t, api.serve(t).URL, time.Minute))
		up, _ := poolChanges(map[string]int{"workers": 3}, map[string]int{"workers": 2})
		_, _, diags := r.scaleEach(clusterWriteContext(trackSent(context.Background()), heldTestCluster(r, held)), heldTestCluster(r, held), up)
		if text := strings.Join(strings.Fields(diagText(diags)), " "); !strings.Contains(text, "The scale request was sent. Nothing more was written.") {
			t.Errorf("calls %v, diagnostics:\n%s", api.calls, text)
		}
	})
}

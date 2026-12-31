package provider

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

const (
	replacementProject  = "demo"
	replacementScope    = ownedRegionPath + "/projects/" + replacementProject
	replacementCatalog  = ownedRegionPath + "/compute/cluster-types/"
	missingReference    = "missing-reference"
	draftReference      = "gpu-preview/versions/ffffffff-0000-4000-8000-000000000001"
	deprecatedReference = "gpu-training/versions/11111111-1111-1111-1111-111111111111"
	securityGroupRef    = replacementScope + "/networking/security-groups/" + missingReference
)

func TestReplacementKeepsObjectWhenReferenceIsMissing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, kind, refPath string
		changes             map[string]any
		planRefusal         string
	}{
		{"cluster type", ownership.Cluster, replacementCatalog + missingReference,
			map[string]any{nameClusterType: replacementCatalog + missingReference}, ""},
		{"instance group type", ownership.InstanceGroup, replacementCatalog + missingReference,
			map[string]any{nameClusterType: replacementCatalog + missingReference}, ""},
		{"cluster draft", ownership.Cluster, replacementCatalog + draftReference,
			map[string]any{nameClusterType: replacementCatalog + draftReference}, ""},
		{"instance group draft", ownership.InstanceGroup, replacementCatalog + draftReference,
			map[string]any{nameClusterType: replacementCatalog + draftReference}, "Node pool is absent from the ClusterType"},
		{"instance group deprecated", ownership.InstanceGroup, replacementCatalog + deprecatedReference,
			map[string]any{nameClusterType: replacementCatalog + deprecatedReference}, ""},
		{"share type", ownership.FileStore, ownedRegionPath + "/storage/share-types/" + missingReference,
			map[string]any{nameShareType: missingReference}, ""},
		{"security group", ownership.Cluster, securityGroupRef,
			map[string]any{"id": "new-object", nameSecurityGroups: []any{missingReference}}, ""},
		{"consumer", ownership.FileStore, replacementScope + "/compute/instance-groups/" + missingReference,
			map[string]any{"id": "new-object", nameConsumers: map[string]any{missingReference: map[string]any{
				"type": "instanceGroup", "network": map[string]any{"type": "ethernet"},
			}}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newReferenceReplacement(t, tc.kind, tc.refPath)
			run := f.run(t, tc.kind, tc.changes)
			var planReads int32
			core := ownershipCore{t: t, start: func() *protocolRun { return run }, between: func() {
				planReads = f.reads.Load()
				run.configure()
			}}
			done := core.apply(t.Context(), f.prior)
			kept := done.row != nil && done.row.value.Equal(f.prior.value)
			if tc.planRefusal != "" {
				t.Logf("plan errors %q, DELETEs %d, row kept %t, plan reads %d", done.planErrs, f.deletes.Load(), kept, f.reads.Load())
				containsAll(t, "plan refusal", strings.Join(done.planErrs, "\n"), tc.planRefusal, "gpu-workers", "gpu-preview")
				if done.action != "" || f.deletes.Load() != 0 || !kept || len(done.applyErrs) != 0 {
					t.Error("expected the existing plan refusal to keep the original row")
				}
				return
			}
			t.Logf("action %q, plan errors %q, plan warnings %q, apply errors %q, DELETEs %d, row kept %t, plan reads %d, apply reads %d",
				done.action, done.planErrs, done.planWarns, done.applyErrs, f.deletes.Load(), kept, planReads, f.reads.Load()-planReads)
			if done.action != coreReplace || len(done.planErrs) != 0 || len(done.applyErrs) == 0 || f.deletes.Load() != 0 || !kept {
				t.Error("expected a replacement plan and a refusal that keeps the original row")
			}
			name := missingReference
			if strings.HasSuffix(tc.refPath, draftReference) {
				name = "gpu-preview"
			}
			if strings.HasSuffix(tc.refPath, deprecatedReference) {
				name = "gpu-training"
			}
			warnings := strings.Join(done.planWarns, "\n")
			if _, checksType := tc.changes[nameClusterType]; checksType {
				// The second plan can still warn that the existing name is in use.
				if strings.Contains(warnings, "Destination cluster type") {
					t.Errorf("the replacement plan checked the cluster type: %s", warnings)
				}
			} else {
				containsAll(t, "plan warning", warnings, "Apply refuses", "keeps the row", name)
				if planReads != 1 {
					t.Errorf("reference reads in plan: %d, want one", planReads)
				}
			}
			containsAll(t, "delete refusal", strings.ToLower(strings.Join(done.applyErrs, "\n")), "nothing was sent", "row stays in state", name)
			if reads := f.reads.Load() - planReads; reads != 1 {
				t.Errorf("reference reads in apply: %d, want one", reads)
			}
		})
	}
}

func TestReplacementClusterTypeDoesNotAddPlanCatalogReads(t *testing.T) {
	t.Parallel()
	const ref = replacementCatalog + "cpu-general"
	f := newReferenceReplacement(t, ownership.Cluster, ref)
	changes := map[string]any{nameClusterType: ref, allowReplaceAttribute: false}
	run := f.run(t, ownership.Cluster, changes)
	_, errs := run.tryPlan(f.prior.value, f.prior.private)
	containsAll(t, "plan refusal", strings.Join(errs, "\n"), "Changing `cluster_type` would replace this cluster", "allow_replace")
	if reads := f.reads.Load(); reads != 0 {
		t.Errorf("a refused replacement read the destination catalog %d times, want zero", reads)
	}
	changes[allowReplaceAttribute] = true
	run = f.run(t, ownership.Cluster, changes)
	plan := run.plan(f.prior.value, f.prior.private)
	want := tftypes.NewAttributePath().WithAttributeName(nameClusterType)
	if len(plan.replace) != 1 || !plan.replace[0].Equal(want) || len(plan.warnings) != 0 {
		t.Errorf("opted-in plan replaces %v with warnings %q, want only %s and no warnings", plan.replace, plan.warnings, want)
	}
	if reads := f.reads.Load(); reads != 1 {
		t.Errorf("opted-in plan read the destination catalog %d times, want one for pool bounds", reads)
	}
}

func TestReplacementWithAvailableVersionBelowDraftHead(t *testing.T) {
	t.Parallel()
	const ref = replacementCatalog + "gpu-inference"
	for _, kind := range []string{ownership.Cluster, ownership.InstanceGroup} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newReferenceReplacement(t, kind, ref)
			f.serveLiteralHead(t, ref, 6, nil)
			changes := map[string]any{"id": "new-object", nameClusterType: ref}
			if kind == ownership.InstanceGroup {
				changes[nameNodePool] = map[string]any{"workers": map[string]any{"size": 1}}
			}
			run := f.run(t, kind, changes)
			var planReads int32
			core := ownershipCore{t: t, start: func() *protocolRun { return run }, between: func() {
				planReads = f.versionReads.Load()
				run.configure()
			}}
			done := core.apply(t.Context(), f.prior)
			if done.action != coreReplace || done.failed() || len(done.planWarns)+len(done.applyWarn) != 0 || f.deletes.Load() != 1 {
				t.Fatalf("action %q, plan errors %q, plan warnings %q, apply errors %q, apply warnings %q, DELETEs %d",
					done.action, done.planErrs, done.planWarns, done.applyErrs, done.applyWarn, f.deletes.Load())
			}
			if done.row == nil || rowText(t, done.row, "cluster_type_resolved") != ref+"/versions/aaaaaaaa-0000-4000-8000-000000000005" {
				t.Fatal("replacement did not bind the newest available version")
			}
			if planReads != 0 || f.versionReads.Load()-planReads != 1 {
				t.Errorf("version history reads: %d in plan and %d in apply, want zero and one", planReads, f.versionReads.Load()-planReads)
			}
		})
	}
}

func TestReplacementKeepsObjectWhenDraftHeadHasNoProvenAvailableVersion(t *testing.T) {
	t.Parallel()
	const ref = replacementCatalog + "gpu-preview"
	for _, tc := range []struct {
		name, diagnostic string
		history          http.HandlerFunc
	}{
		{name: "empty", diagnostic: "Destination cluster type is unavailable"},
		{name: "500", diagnostic: "500", history: func(w http.ResponseWriter, _ *http.Request) {
			writeTestError(t, w, http.StatusInternalServerError, "Version history read failed")
		}},
		{name: "incomplete", diagnostic: "offset paging metadata", history: func(w http.ResponseWriter, _ *http.Request) {
			writeTestJSON(t, w, http.StatusOK, map[string]any{"versions": []any{}, "totalCount": 1})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newReferenceReplacement(t, ownership.Cluster, ref)
			f.serveLiteralHead(t, ref, 1, tc.history)
			run := f.run(t, ownership.Cluster, map[string]any{"id": "new-object", nameClusterType: ref})
			plan, warnings := f.plan(t, run)
			if warnings != "" {
				t.Errorf("plan warned about the destination type: %q", warnings)
			}
			if f.versionReads.Load() != 0 {
				t.Errorf("plan made %d history reads, want zero", f.versionReads.Load())
			}
			run.configure()
			done := run.destroy(f.prior.value, plan.private)
			errs := strings.Join(diagnosticErrors(done.diags), "\n")
			containsAll(t, "delete refusal", strings.ToLower(errs), "nothing was sent", "row stays in state", strings.ToLower(tc.diagnostic))
			if tc.history != nil {
				containsAll(t, "delete refusal", errs, "Could not check whether the cluster can be replaced")
			}
			if f.deletes.Load() != 0 || !done.state.Equal(f.prior.value) || f.versionReads.Load() != 1 {
				t.Errorf("sent %d history GETs and %d DELETEs, row kept %t", f.versionReads.Load(), f.deletes.Load(), done.state.Equal(f.prior.value))
			}
		})
	}
}

func (f *referenceReplacement) serveLiteralHead(t *testing.T, ref string, version int, history http.HandlerFunc) {
	t.Helper()
	f.catalogAnswer = func(w http.ResponseWriter, req *http.Request) bool {
		switch req.URL.Path {
		case ref:
			id := strings.TrimPrefix(ref, replacementCatalog)
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"id": id, "selfLink": ref, "version": version, "status": "draft", "nodePools": []any{},
			})
			return true
		case ref + "/versions":
			f.versionReads.Add(1)
			if req.URL.RawQuery != "status=available" {
				t.Errorf("version history query %q, want status=available", req.URL.RawQuery)
			}
			if history != nil {
				history(w, req)
				return true
			}
		}
		return false
	}
}

func TestReplacementKeepsObjectWhenReferenceReadFails(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusForbidden, http.StatusInternalServerError, http.StatusNotFound, http.StatusOK} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Parallel()
			f := newReferenceReplacement(t, ownership.Cluster, securityGroupRef)
			run := f.run(t, ownership.Cluster, map[string]any{"id": "new-object", nameSecurityGroups: []any{missingReference}})
			f.readStatus.Store(int32(status))
			plan, warnings := f.plan(t, run)
			if status == http.StatusOK {
				containsAll(t, "deleting group warning", warnings, "Destination security group not found", "is being deleted")
			} else if strings.Contains(warnings, "Destination security group not found") {
				t.Errorf("the read error does not establish absence: %s", warnings)
			}
			run.configure()
			done := run.destroy(f.prior.value, plan.private)
			errs := strings.Join(diagnosticErrors(done.diags), "\n")
			containsAll(t, "delete refusal", strings.ToLower(errs), "nothing was sent", "row stays in state")
			if status == http.StatusOK {
				containsAll(t, "delete refusal", errs, "Destination security group not found", "is being deleted")
			} else {
				containsAll(t, "delete refusal", errs, "Could not check whether", strconv.Itoa(status))
			}
			if f.deletes.Load() != 0 || !done.state.Equal(f.prior.value) || f.reads.Load() != 2 {
				t.Errorf("sent %d GETs and %d DELETEs, row kept %t", f.reads.Load(), f.deletes.Load(), done.state.Equal(f.prior.value))
			}
		})
	}
}

// A group that the same apply creates may not be there yet, and a caller may lack
// the permission to read it. Neither stops the delete. An outage does, because the
// create that follows would meet it too.
func TestReplacementKeepsObjectWhenItsNewReferenceCannotBeReached(t *testing.T) {
	t.Parallel()
	for _, status := range []int{
		http.StatusForbidden, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout, droppedRead,
	} {
		for name, id := range map[string]any{"known name": "new-object", "unknown name": tftypes.UnknownValue} {
			t.Run(fmt.Sprintf("%d/%s", status, name), func(t *testing.T) {
				t.Parallel()
				f := newReferenceReplacement(t, ownership.Cluster, securityGroupRef)
				run := f.run(t, ownership.Cluster, map[string]any{"id": id, nameSecurityGroups: []any{missingReference}})
				group := f.run(t, ownership.SecurityGroup, map[string]any{"id": missingReference})
				group.plan(tftypes.NewValue(group.obj, nil), nil)
				plan, _ := f.plan(t, run)
				run.configure()
				f.readStatus.Store(int32(status))
				done := run.destroy(f.prior.value, plan.private)
				errs := strings.Join(diagnosticErrors(done.diags), "\n")
				if status != http.StatusForbidden {
					containsAll(t, "delete refusal", errs, "Could not check whether the cluster can be replaced",
						"Nothing was sent", "row stays in state", "apply again")
					if f.deletes.Load() != 0 || !done.state.Equal(f.prior.value) {
						t.Fatalf("sent %d DELETEs, row kept %t", f.deletes.Load(), done.state.Equal(f.prior.value))
					}
					f.readStatus.Store(0)
					done = run.destroy(f.prior.value, plan.private)
					errs = strings.Join(diagnosticErrors(done.diags), "\n")
				}
				if errs != "" || f.deletes.Load() != 1 || !done.state.IsNull() {
					t.Errorf("sent %d DELETEs, row gone %t, errors %s", f.deletes.Load(), done.state.IsNull(), errs)
				}
			})
		}
	}
}

func TestReplacementReferenceDoesNotBlockPlainDestroy(t *testing.T) {
	t.Parallel()
	f := newReferenceReplacement(t, ownership.FileStore, ownedRegionPath+"/storage/share-types/"+missingReference)
	run := f.run(t, ownership.FileStore, map[string]any{nameShareType: missingReference})
	plan, warnings := f.plan(t, run)
	containsAll(t, "replacement warning", warnings, "Destination share type not found")
	reads := f.reads.Load()
	run.configure()
	destroyPlan := run.planDelete(&coreRow{value: f.prior.value, private: plan.private})
	done := run.destroy(f.prior.value, destroyPlan.private)
	if errs := diagnosticErrors(done.diags); len(errs) != 0 || !done.state.IsNull() || f.deletes.Load() != 1 || f.reads.Load() != reads {
		t.Errorf("plain destroy sent %d reference GETs and %d DELETEs, row gone %t, errors %q",
			f.reads.Load()-reads, f.deletes.Load(), done.state.IsNull(), errs)
	}
}

func TestReplacementReferenceCanBeCreatedInTheSameApply(t *testing.T) {
	t.Parallel()
	for _, project := range []string{replacementProject, "other-project"} {
		t.Run(project, func(t *testing.T) {
			t.Parallel()
			f := newReferenceReplacement(t, ownership.Cluster, securityGroupRef)
			run := f.run(t, ownership.Cluster, map[string]any{"id": "new-object", nameSecurityGroups: []any{missingReference}})
			owner := f.run(t, ownership.SecurityGroup, map[string]any{"id": missingReference, nameProject: project})
			null := tftypes.NewValue(owner.obj, nil)
			ownerPlan := owner.plan(null, nil)
			ownerReads := f.reads.Load()
			plan, warnings := f.plan(t, run)
			run.configure()
			done := run.destroy(f.prior.value, plan.private)
			errs := diagnosticErrors(done.diags)
			if project != replacementProject {
				containsAll(t, "plan warning", warnings, "Destination security group not found", missingReference)
				containsAll(t, "delete refusal", strings.Join(errs, "\n"), "Destination security group not found", missingReference)
				if f.deletes.Load() != 0 || !done.state.Equal(f.prior.value) || f.reads.Load() != 2 {
					t.Errorf("a create in another project cannot exempt the reference: %d reads, %d DELETEs", f.reads.Load(), f.deletes.Load())
				}
				return
			}
			if strings.Contains(warnings, "Destination security group not found") || len(errs) != 0 ||
				!done.state.IsNull() || f.deletes.Load() != 1 || f.reads.Load() != ownerReads+1 {
				t.Fatalf("planned group: warnings %q, errors %q, %d replacement reference reads, %d DELETEs",
					warnings, errs, f.reads.Load()-ownerReads, f.deletes.Load())
			}
			group := owner.apply(t.Context(), null, ownerPlan)
			if errs := diagnosticErrors(group.diags); len(errs) != 0 || group.state.IsNull() {
				t.Fatalf("create security group: %q", errs)
			}
			cluster := run.apply(t.Context(), tftypes.NewValue(run.obj, nil), plan)
			if errs := diagnosticErrors(cluster.diags); len(errs) != 0 || cluster.state.IsNull() {
				t.Fatalf("create replacement cluster: %q", errs)
			}
			if id := rowText(t, &coreRow{value: cluster.state}, "id"); id != "new-object" {
				t.Errorf("replacement ID = %q", id)
			}
		})
	}
}

func TestReplacementReferenceSkipsUnknownAndNonReplacement(t *testing.T) {
	t.Parallel()
	t.Run("unknown", func(t *testing.T) {
		f := newReferenceReplacement(t, ownership.Cluster, securityGroupRef)
		run := f.run(t, ownership.Cluster, map[string]any{"id": "new-object", nameSecurityGroups: tftypes.UnknownValue})
		plan, warnings := f.plan(t, run)
		run.configure()
		done := run.destroy(f.prior.value, plan.private)
		if errs := diagnosticErrors(done.diags); len(errs) != 0 || f.reads.Load() != 0 || f.deletes.Load() != 1 || !done.state.IsNull() {
			t.Errorf("unknown reference: warnings %q, errors %q, %d reference reads, %d DELETEs", warnings, errs, f.reads.Load(), f.deletes.Load())
		}
	})
	t.Run("update", func(t *testing.T) {
		f := newReferenceReplacement(t, ownership.FileStore, ownedRegionPath+"/storage/share-types/general")
		run := f.run(t, ownership.FileStore, map[string]any{nameDisplayName: "New display name"})
		core := ownershipCore{t: t, start: func() *protocolRun { return run }, between: run.configure}
		done := core.apply(t.Context(), f.prior)
		if done.failed() || done.action != coreUpdate || f.reads.Load() != 0 || f.deletes.Load() != 0 {
			t.Errorf("in-place update: action %q, plan errors %q, apply errors %q, %d reference reads, %d DELETEs",
				done.action, done.planErrs, done.applyErrs, f.reads.Load(), f.deletes.Load())
		}
	})
}

// droppedRead ends the connection before an answer.
const droppedRead = 1

type referenceReplacement struct {
	provider      inProcessGroupProvider
	prior         *coreRow
	reads         atomic.Int32
	deletes       atomic.Int32
	readStatus    atomic.Int32
	versionReads  atomic.Int32
	catalogAnswer func(http.ResponseWriter, *http.Request) bool
}

func newReferenceReplacement(t *testing.T, kind, refPath string) *referenceReplacement {
	t.Helper()
	api, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	f := &referenceReplacement{}
	oldPath := worldKinds(replacementProject, "old-object")[kind].collection + "/old-object"
	wire := retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodDelete && req.URL.Path == oldPath {
			f.deletes.Add(1)
		}
		if req.Method == http.MethodGet && req.URL.Path == refPath {
			f.reads.Add(1)
			if status := int(f.readStatus.Load()); status != 0 {
				if status == droppedRead {
					return nil, io.ErrUnexpectedEOF
				}
				w := httptest.NewRecorder()
				switch status {
				case http.StatusOK:
					writeTestJSON(t, w, status, map[string]any{"id": missingReference, "state": stateDeleting})
				case http.StatusNotFound:
					http.Error(w, "route not found", status)
				default:
					writeTestError(t, w, status, http.StatusText(status))
				}
				return w.Result(), nil
			}
		}
		if req.Method == http.MethodGet && f.catalogAnswer != nil {
			w := httptest.NewRecorder()
			if f.catalogAnswer(w, req) {
				return w.Result(), nil
			}
		}
		return api.RoundTrip(req)
	})
	id, secret := api.ServiceAccount()
	client, err := k0rdent.New(api.Endpoint(), k0rdent.WithTransport(wire),
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil)))
	if err != nil {
		t.Fatal(err)
	}
	f.provider = inProcessGroupProvider{aiProvider: &aiProvider{}, meta: &Meta{
		Client: client, Endpoint: api.Endpoint(), Region: formalRegion, Project: replacementProject,
		Wait: waitConfig{Interval: time.Millisecond, Timeout: 3 * time.Second},
	}}
	run := f.run(t, kind, nil)
	null := tftypes.NewValue(run.obj, nil)
	plan := run.plan(null, nil)
	run.configure()
	done := run.apply(t.Context(), null, plan)
	if errs := diagnosticErrors(done.diags); len(errs) != 0 || done.state.IsNull() {
		t.Fatalf("create original: %q", errs)
	}
	f.prior = &coreRow{value: done.state, private: done.private}
	f.reads.Store(0)
	return f
}

func (f *referenceReplacement) run(t *testing.T, kind string, changes map[string]any) *protocolRun {
	t.Helper()
	w := worldKinds(replacementProject, "old-object")[kind]
	run := newProtocolRunWithProvider(t, f.provider.meta.Endpoint, w.suffix, nil, nil, f.provider)
	w.config["id"] = "old-object"
	if _, guarded := run.obj.AttributeTypes[allowReplaceAttribute]; guarded {
		w.config[allowReplaceAttribute] = true
	}
	for name, value := range changes {
		w.config[name] = value
	}
	run.config = tfValue(t, "", run.obj, w.config)
	return run
}

func (f *referenceReplacement) plan(t *testing.T, run *protocolRun) (protoPlan, string) {
	t.Helper()
	core := ownershipCore{t: t}
	var out coreRun
	next, ok := core.plan(run, f.prior, &out)
	if !ok || next.action != coreReplace {
		t.Fatalf("expected replacement, got %q with errors %q", next.action, out.planErrs)
	}
	return next.plan, strings.Join(out.planWarns, "\n")
}

func TestReplacementWaitsOnceForAllItsGroups(t *testing.T) {
	t.Parallel()
	const window = 10 * time.Second
	next := plannedID{region: "r", project: "p", id: "new"}
	for _, tc := range []struct {
		name             string
		planned, reached bool
		appears          time.Duration
		takes            time.Duration
		refused          string
		looks            int
	}{
		{name: "there", takes: 0, looks: 3},
		{name: "never there", appears: time.Hour, takes: window, refused: "g0", looks: 11},
		{name: "planned, not reached", planned: true, appears: time.Hour, takes: window / 5, looks: 5},
		{name: "planned, reached, fails", planned: true, reached: true, appears: time.Hour, takes: 3 * window, refused: "g0", looks: 31},
		{name: "planned, reached, one after another", planned: true, reached: true, appears: window, takes: 2 * window, looks: 23},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				m := &Meta{Wait: waitConfig{ReferenceWindow: window}}
				var refs []referenceGroup
				appears := map[string]time.Duration{"g0": tc.appears, "g1": tc.appears * 2, "g2": 0}
				for _, id := range []string{"g0", "g1", "g2"} {
					refs = append(refs, referenceGroup{ID: id, Created: tc.planned})
					if tc.reached {
						m.plannedIDs.create(plannedID{kind: securityGroupResourceSuffix, region: "r", project: "p", id: id}, "")
					}
				}
				start, looks := time.Now(), 0
				why, err := m.awaitGroups(t.Context(), next, securityGroupResourceSuffix, "security group", refs, func(_ context.Context, id string) createLookup {
					looks++
					return createLookup{found: time.Since(start) >= appears[id]}
				})
				if err != nil || why.none() != (tc.refused == "") || !strings.Contains(why.Detail, tc.refused) {
					t.Errorf("refusal %+v, error %v, want one for %q", why, err, tc.refused)
				}
				if took := time.Since(start); took != tc.takes || looks != tc.looks {
					t.Errorf("took %s and %d looks, want %s and %d", took, looks, tc.takes, tc.looks)
				}
			})
		})
	}
}

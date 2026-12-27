package provider

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const (
	unprovenOurUID   = "00000000-0000-4000-8000-0000000000cc"
	unprovenOtherUID = "00000000-0000-4000-8000-0000000000dd"
)

// unprovenKind is a kind whose generated ID is its only proof: no create token.
type unprovenKind struct {
	name     string
	build    func(meta *Meta) resource.Resource
	plan     func(t *testing.T) tfsdk.Plan
	imported func(t *testing.T, id string) tfsdk.State
	// importPrefix is what the import ID puts before the generated ID.
	importPrefix string
	body         func(id string) map[string]any
}

func unprovenKinds() []unprovenKind {
	return []unprovenKind{
		{
			name: nameProject,
			build: func(meta *Meta) resource.Resource {
				return withMeta(&projectResource{}, meta)
			},
			plan: func(t *testing.T) tfsdk.Plan {
				return tfsdk.Plan(projectState(t, map[string]tftypes.Value{
					"region": str("local"), "id": tftypes.NewValue(tftypes.String, tftypes.UnknownValue),
				}))
			},
			imported: func(t *testing.T, id string) tfsdk.State {
				return projectState(t, map[string]tftypes.Value{"id": str(id)})
			},
			importPrefix: "org-ml/",
			body: func(id string) map[string]any {
				body := projectBody("active", "", "")
				body["id"], body["uid"] = id, unprovenOurUID
				body["selfLink"] = "/v1/regions/global/organizations/org-ml/projects/" + id
				return body
			},
		},
		{
			name: fileStoreKind,
			build: func(meta *Meta) resource.Resource {
				return withMeta(&fileStoreResource{}, meta)
			},
			plan: func(t *testing.T) tfsdk.Plan {
				raw, s := testValue(t, &fileStoreResource{}, fileStorePlan(map[string]tftypes.Value{"id": tftypes.NewValue(tftypes.String, nil)}))
				return tfsdk.Plan{Raw: raw, Schema: s.Schema}
			},
			imported: func(t *testing.T, id string) tfsdk.State {
				raw, s := testValue(t, &fileStoreResource{}, fileStorePlan(map[string]tftypes.Value{"id": str(id)}))
				return tfsdk.State{Raw: raw, Schema: s.Schema}
			},
			importPrefix: "test/elsewhere/",
			body: func(id string) map[string]any {
				body := fileStoreBody("active")
				body["id"], body["uid"] = id, unprovenOurUID
				body["selfLink"] = "/v1/regions/test/projects/elsewhere/storage/file-stores/" + id
				return body
			},
		},
		{
			name: instanceGroupKind,
			build: func(meta *Meta) resource.Resource {
				return withMeta(&instanceGroupResource{}, meta)
			},
			plan: func(t *testing.T) tfsdk.Plan {
				raw, s := testValue(t, &instanceGroupResource{}, unprovenGroupPlan(tftypes.NewValue(tftypes.String, nil)))
				return tfsdk.Plan{Raw: raw, Schema: s.Schema}
			},
			imported: func(t *testing.T, id string) tfsdk.State {
				raw, s := testValue(t, &instanceGroupResource{}, unprovenGroupPlan(str(id)))
				return tfsdk.State{Raw: raw, Schema: s.Schema}
			},
			importPrefix: "test/elsewhere/",
			body: func(id string) map[string]any {
				return map[string]any{
					"id": id, "uid": unprovenOurUID, "state": "active",
					"clusterType": "/v1/regions/test/compute/cluster-types/test",
					"nodePools":   []any{map[string]any{"nodePool": "workers", "desiredCount": 1}},
					"selfLink":    "/v1/regions/test/projects/elsewhere/compute/instance-groups/" + id,
				}
			},
		},
	}
}

func unprovenGroupPlan(id tftypes.Value) map[string]tftypes.Value {
	pool := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"size": tftypes.Number}}
	return map[string]tftypes.Value{
		"id": id, "cluster_type": str("/v1/regions/test/compute/cluster-types/test"),
		"region": str("test"), "project": str("elsewhere"),
		"node_pool": tftypes.NewValue(tftypes.Map{ElementType: pool}, map[string]tftypes.Value{
			"workers": tftypes.NewValue(pool, map[string]tftypes.Value{"size": tftypes.NewValue(tftypes.Number, 1)}),
		}),
	}
}

// The read-back shapes. Only the first names the generated ID.
const (
	namesIt               = "names it"
	namesItWithoutUID     = "names it, without a UID"
	namesNoIDNorSelfLink  = "names no id and has no self link"
	namesItOnlyBySelfLink = "names it only by its self link"
	answersNotFound       = "answers 404"
	proofReadFails        = "read fails"
)

// unprovenPlatform answers the create with a 502 and every read of the object
// with a 500 until creating is cleared, so the create keeps its generated ID
// with no UID. After that the object reads back in the given shape.
type unprovenPlatform struct {
	t    *testing.T
	kind unprovenKind

	mu       sync.Mutex
	creating bool
	shape    string
	sent     []string
	reads    int
	onRead   func(int)
	deletes  int
	writes   int
	deleted  bool
}

func (p *unprovenPlatform) serve(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	last := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	reply := func(status int, body map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if body == nil {
			return
		}
		if err := json.NewEncoder(w).Encode(body); err != nil {
			p.t.Errorf("write: %v", err)
		}
	}
	switch {
	case r.Method == http.MethodPost:
		var sent struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			p.t.Errorf("create body: %v", err)
		}
		p.sent = append(p.sent, sent.ID)
		reply(http.StatusBadGateway, projectError(http.StatusBadGateway, "BAD_GATEWAY", "upstream went away"))
	case r.Method == http.MethodDelete:
		p.deletes++
		p.deleted = true
		reply(http.StatusNoContent, nil)
	case r.Method == http.MethodPatch || r.Method == http.MethodPut:
		p.writes++
		reply(http.StatusOK, p.shaped(last))
	case r.URL.Path == "/v1/regions":
		reply(http.StatusOK, map[string]any{"regions": []map[string]any{region("local", true), region("test", true)}})
	case !strings.HasPrefix(last, generatedIDPrefix):
		reply(http.StatusOK, holdsBody(last, []any{}))
	case p.creating:
		reply(http.StatusInternalServerError, projectError(http.StatusInternalServerError, "INTERNAL", "read failed"))
	case p.deleted:
		reply(http.StatusNotFound, projectError(http.StatusNotFound, "NOT_FOUND", "not found"))
	default:
		p.reads++
		if p.onRead != nil {
			p.onRead(p.reads)
		}
		reply(http.StatusOK, p.shaped(last))
	}
}

func (p *unprovenPlatform) shaped(id string) map[string]any {
	body := p.kind.body(id)
	switch p.shape {
	case namesItWithoutUID:
		delete(body, "uid")
	case namesNoIDNorSelfLink:
		delete(body, "id")
		delete(body, "selfLink")
		body["uid"] = unprovenOtherUID
	case namesItOnlyBySelfLink:
		delete(body, "id")
		body["uid"] = unprovenOtherUID
	}
	return body
}

func (p *unprovenPlatform) readAs(shape string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.creating, p.shape = shape == proofReadFails, shape
	p.deleted = shape == answersNotFound
}

// sends is how many deletes and writes reached the object.
func (p *unprovenPlatform) sends() (deletes, writes int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.deletes, p.writes
}

// runUnconfirmedCreate runs a create whose answer and read back are both lost, and
// returns the state and private state it leaves, the way Terraform keeps them
// for a tainted resource.
func runUnconfirmedCreate(t *testing.T, kind unprovenKind) (resource.Resource, *unprovenPlatform, resource.CreateResponse) {
	t.Helper()
	platform := &unprovenPlatform{t: t, kind: kind, creating: true}
	server := httptest.NewServer(http.HandlerFunc(platform.serve))
	t.Cleanup(server.Close)
	r := kind.build(testClusterMeta(t, server.URL, time.Minute))
	plan := kind.plan(t)
	resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(plan.Raw.Type(), nil), Schema: plan.Schema}}
	freshPrivate(t, &resp.Private, nil)
	r.Create(t.Context(), resource.CreateRequest{Plan: plan}, &resp)
	if !resp.Diagnostics.HasError() {
		t.Fatalf("the create was confirmed: %v", resp.Diagnostics)
	}
	if got := stateID(t, resp.State); len(platform.sent) == 0 || got != platform.sent[0] || !strings.HasPrefix(got, generatedIDPrefix) {
		t.Fatalf("state id = %q after creates %v, want the generated id kept: %v", got, platform.sent, resp.Diagnostics)
	}
	if held := heldUID(t.Context(), resp.Private); held != "" {
		t.Fatalf("the unconfirmed create holds uid %q", held)
	}
	hidesUnprovenID(t, diagText(resp.Diagnostics), platform.sent[0])
	return r, platform, resp
}

func refreshUnproven(t *testing.T, r resource.Resource, state tfsdk.State, private *resource.CreateResponse) resource.ReadResponse {
	t.Helper()
	req := resource.ReadRequest{State: state, Private: private.Private}
	resp := resource.ReadResponse{State: state, Private: private.Private}
	r.Read(t.Context(), req, &resp)
	return resp
}

func heldMarker(t *testing.T, private privateState) string {
	t.Helper()
	raw, d := private.GetKey(t.Context(), "unproven_create")
	if d.HasError() {
		t.Fatal(d)
	}
	return string(raw)
}

// checkUnprovenShapes runs one proof case for each kind and read-back shape.
func checkUnprovenShapes(t *testing.T, kinds []unprovenKind, shapes []string,
	check func(t *testing.T, kind unprovenKind, shape string)) {
	t.Helper()
	for _, kind := range kinds {
		for _, shape := range shapes {
			t.Run(kind.name+"/"+shape, func(t *testing.T) {
				check(t, kind, shape)
			})
		}
	}
}

func checkRefusedUnprovenState(t *testing.T, prior, current tfsdk.State, diags diag.Diagnostics) {
	t.Helper()
	if !diags.HasError() {
		t.Fatal("the unproven operation wasn't refused")
	}
	if !current.Raw.Equal(prior.Raw) {
		t.Errorf("the refused operation changed state: %v", current.Raw)
	}
}

// A create whose answer and own read back both failed keeps its generated ID
// in state with no UID. The next refresh is that create's recovery, so like
// the create's read back it binds only a body that names the generated ID.
// Any other body is refused with the import, and state stays as it was, so
// the replace or destroy the tainted row plans next can't reach that object.
func TestAnUnconfirmedCreatesRefreshBindsOnlyABodyThatNamesItsID(t *testing.T) {
	checkUnprovenShapes(t, unprovenKinds(), []string{namesIt, namesNoIDNorSelfLink, namesItOnlyBySelfLink}, checkUnprovenRefresh)
}

func checkUnprovenRefresh(t *testing.T, kind unprovenKind, shape string) {
	r, platform, created := runUnconfirmedCreate(t, kind)
	id := platform.sent[0]
	platform.readAs(shape)
	resp := refreshUnproven(t, r, created.State, &created)
	if shape == namesIt {
		checkProvenRefresh(t, resp, id)
		return
	}
	checkRefusedRefresh(t, kind, created, resp, id)
}

func checkProvenRefresh(t *testing.T, resp resource.ReadResponse, id string) {
	t.Helper()
	if resp.Diagnostics.HasError() {
		t.Fatalf("a body naming the generated id was refused: %v", resp.Diagnostics)
	}
	if held := heldUID(t.Context(), resp.Private); held != unprovenOurUID {
		t.Errorf("uid held = %q, want %q", held, unprovenOurUID)
	}
	if got := stateID(t, resp.State); got != id {
		t.Errorf("state id = %q, want %q", got, id)
	}
	if marker := heldMarker(t, resp.Private); marker != "" {
		t.Errorf("the create's record outlived the proof: %s", marker)
	}
}

func checkRefusedRefresh(t *testing.T, kind unprovenKind, created resource.CreateResponse, resp resource.ReadResponse, id string) {
	t.Helper()
	if !resp.Diagnostics.HasError() {
		t.Fatalf("a body that names no id was bound: uid %q, %v", heldUID(t.Context(), resp.Private), resp.Diagnostics)
	}
	checkRefusedUnprovenState(t, created.State, resp.State, resp.Diagnostics)
	if held := heldUID(t.Context(), resp.Private); held != "" {
		t.Errorf("the refused refresh recorded uid %q", held)
	}
	containsAll(t, "the refusal", diagText(resp.Diagnostics), "names no ID",
		"terraform state rm <address>", "terraform import <address> "+kind.importPrefix+"<generated-id>")
	if detail := diagText(resp.Diagnostics); !hasReimportSteps(detail, kind.importPrefix+"<generated-id>") {
		t.Errorf("recovery commands are missing or out of order: %s", detail)
	}
	hidesUnprovenID(t, diagText(resp.Diagnostics), id)
}

// A body that names the ID without a UID can't be bound, so the create's
// record stays, and a later body that names no ID is still refused.
func TestAnUnconfirmedCreatesRecordOutlivesARefreshWithoutAUID(t *testing.T) {
	for _, kind := range unprovenKinds() {
		t.Run(kind.name, func(t *testing.T) {
			r, platform, created := runUnconfirmedCreate(t, kind)
			platform.readAs(namesItWithoutUID)
			first := refreshUnproven(t, r, created.State, &created)
			if held := heldUID(t.Context(), first.Private); held != "" {
				t.Fatalf("a body without a UID recorded uid %q", held)
			}
			platform.readAs(namesNoIDNorSelfLink)
			second := refreshUnproven(t, r, created.State, &created)
			if !second.Diagnostics.HasError() || heldUID(t.Context(), second.Private) != "" {
				t.Fatalf("after a refresh without a UID, a body that names no id was bound: %v", second.Diagnostics)
			}
		})
	}
}

// The refusal's way out is `terraform state rm` and then the import. An
// import is the user's say-so and keeps no create record, so its own refresh
// binds what it reads, as before, and doesn't refuse the import it was told
// to run.
func TestTheImportAnUnconfirmedRefreshGivesIsNotRefusedByItsOwnRefresh(t *testing.T) {
	for _, kind := range unprovenKinds() {
		t.Run(kind.name, func(t *testing.T) {
			r, platform, _ := runUnconfirmedCreate(t, kind)
			platform.readAs(namesNoIDNorSelfLink)
			state := kind.imported(t, platform.sent[0])
			req := resource.ReadRequest{State: state}
			freshPrivate(t, &req.Private, nil)
			if ds := importingKey.set(t.Context(), req.Private, true); ds.HasError() {
				t.Fatal(ds)
			}
			resp := resource.ReadResponse{State: req.State, Private: req.Private}
			r.Read(t.Context(), req, &resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("the import's refresh was refused: %v", resp.Diagnostics)
			}
			if got := stateID(t, resp.State); got != platform.sent[0] {
				t.Fatalf("imported ID = %q, want %q", got, platform.sent[0])
			}
			if held := heldUID(t.Context(), resp.Private); held != unprovenOtherUID {
				t.Errorf("uid held = %q, want the imported %q", held, unprovenOtherUID)
			}
		})
	}
}

// With -refresh=false the tainted row's replace or destroy reaches Delete
// with no refresh first. The delete reads the generated ID and sends nothing
// unless the body names it.
func TestAnUnconfirmedCreatesDeleteSendsNothingUnlessTheBodyNamesItsID(t *testing.T) {
	checkUnprovenShapes(t, unprovenKinds(), []string{namesIt, namesNoIDNorSelfLink, namesItOnlyBySelfLink}, checkUnprovenDelete)
}

func checkUnprovenDelete(t *testing.T, kind unprovenKind, shape string) {
	r, platform, created := runUnconfirmedCreate(t, kind)
	id := platform.sent[0]
	platform.readAs(shape)
	resp := resource.DeleteResponse{State: created.State, Private: created.Private}
	r.Delete(t.Context(), resource.DeleteRequest{State: created.State, Private: created.Private}, &resp)
	deletes, _ := platform.sends()
	if shape == namesIt {
		if deletes == 0 {
			t.Fatalf("a body naming the generated id wasn't deleted: %v", resp.Diagnostics)
		}
		return
	}
	if deletes != 0 {
		t.Fatalf("sent %d deletes for a body that names no id: %v", deletes, resp.Diagnostics)
	}
	checkRefusedUnprovenState(t, created.State, resp.State, resp.Diagnostics)
	containsAll(t, "the refusal", diagText(resp.Diagnostics), "names no ID", "sent nothing",
		"terraform state rm <address>", "terraform import <address> "+kind.importPrefix+"<generated-id>")
	hidesUnprovenID(t, diagText(resp.Diagnostics), id)
}

// A delete whose proof read fails can't prove the object, so it sends nothing
// and gives the same advice as a body that names no ID.
func TestReviewDeleteProofReadErrorSendsNothing(t *testing.T) {
	for _, kind := range unprovenKinds() {
		t.Run(kind.name, func(t *testing.T) {
			r, platform, created := runUnconfirmedCreate(t, kind)
			id := platform.sent[0]
			platform.readAs(proofReadFails)
			resp := resource.DeleteResponse{State: created.State, Private: created.Private}
			r.Delete(t.Context(), resource.DeleteRequest{State: created.State, Private: created.Private}, &resp)
			if deletes, _ := platform.sends(); deletes != 0 {
				t.Fatalf("sent %d deletes after the proof read failed: %v", deletes, resp.Diagnostics)
			}
			if !resp.Diagnostics.HasError() || !resp.State.Raw.Equal(created.State.Raw) {
				t.Fatalf("the refused delete didn't keep the row: state=%v, %v", resp.State.Raw, resp.Diagnostics)
			}
			containsAll(t, "the refusal", diagText(resp.Diagnostics), "Reading it before the delete failed",
				"sent nothing", "terraform state rm <address>", "terraform import <address> "+kind.importPrefix+"<generated-id>")
			hidesUnprovenID(t, diagText(resp.Diagnostics), id)
		})
	}
}

// After `terraform untaint`, an apply with -refresh=false and a changed
// attribute reaches Update with the row's state and private state and no
// refresh first. Like the delete, the update reads the generated ID and
// sends nothing unless the body names it. A 404 or a failed read stops it
// too, and a refused update leaves state as it was, not as planned.
func TestAnUnconfirmedCreatesUpdateSendsNothingUnlessTheBodyNamesItsID(t *testing.T) {
	shapes := []string{namesIt, namesNoIDNorSelfLink, namesItOnlyBySelfLink, answersNotFound, proofReadFails}
	checkUnprovenShapes(t, unprovenKinds(), shapes, checkUnprovenUpdate)
}

func checkUnprovenUpdate(t *testing.T, kind unprovenKind, shape string) {
	r, platform, created := runUnconfirmedCreate(t, kind)
	id := platform.sent[0]
	platform.readAs(shape)
	plan := tfsdk.Plan(created.State)
	if d := plan.SetAttribute(t.Context(), path.Root("display_name"), "renamed"); d.HasError() {
		t.Fatal(d)
	}
	req := resource.UpdateRequest{State: created.State, Plan: plan, Private: created.Private}
	// The framework starts an update's state from the plan.
	resp := resource.UpdateResponse{State: tfsdk.State(plan), Private: created.Private}
	r.Update(t.Context(), req, &resp)
	_, writes := platform.sends()
	if shape == namesIt {
		if writes == 0 {
			t.Fatalf("a body naming the generated id wasn't updated: %v", resp.Diagnostics)
		}
		return
	}
	if writes != 0 {
		t.Fatalf("sent %d writes to an object it couldn't prove: %v", writes, resp.Diagnostics)
	}
	checkRefusedUnprovenState(t, created.State, resp.State, resp.Diagnostics)
	found := map[string]string{
		namesNoIDNorSelfLink:  "found one that names no ID",
		namesItOnlyBySelfLink: "found one that names no ID",
		answersNotFound:       "answered 404",
		proofReadFails:        "failed",
	}
	containsAll(t, "the refusal", diagText(resp.Diagnostics), "Reading it before the update "+found[shape],
		"The update sent nothing", "terraform state rm <address>", "terraform import <address> "+kind.importPrefix+"<generated-id>")
	hidesUnprovenID(t, diagText(resp.Diagnostics), id)
}

// A refresh that reads a body naming the ID without a UID while the object is
// still creating binds it and keeps the create's record, so state says
// `creating`. After `terraform untaint`, an apply with -refresh=false and no
// change in config plans only the create's resume, which binds what it reads.
// So the resume reads the generated ID first, like any update, and a body
// that names no ID stops it with nothing sent and state and the record kept.
// Only the kinds that resume a create are here: the project doesn't.
func TestReviewResumeAfterUIDlessCreatingRefresh(t *testing.T) {
	checkUnprovenShapes(t, unprovenKinds()[1:], []string{namesIt, namesNoIDNorSelfLink, namesItOnlyBySelfLink}, checkUnprovenResume)
}

type unprovenResume struct {
	kind     unprovenKind
	r        resource.Resource
	platform *unprovenPlatform
	read     resource.ReadResponse
	activate func()
}

// prepareUnprovenResume reaches the UID-less creating state that planResume
// receives after an untaint and a no-change apply with refresh disabled.
func prepareUnprovenResume(t *testing.T, base unprovenKind) unprovenResume {
	t.Helper()
	var mu sync.Mutex
	objectState := creatingState
	kind := base
	kind.body = func(id string) map[string]any {
		body := base.body(id)
		mu.Lock()
		body[nameState] = objectState
		mu.Unlock()
		return body
	}
	r, platform, created := runUnconfirmedCreate(t, kind)
	platform.readAs(namesItWithoutUID)
	read := refreshUnproven(t, r, created.State, &created)
	if read.Diagnostics.HasError() || priorState(t.Context(), read.State) != creatingState ||
		heldMarker(t, read.Private) == "" || heldUID(t.Context(), read.Private) != "" {
		t.Fatalf("setup: want a creating row with the record and no UID, got state %q, uid %q: %v",
			priorState(t.Context(), read.State), heldUID(t.Context(), read.Private), read.Diagnostics)
	}
	return unprovenResume{kind: kind, r: r, platform: platform, read: read, activate: func() {
		mu.Lock()
		objectState = "active"
		mu.Unlock()
	}}
}

// unprovenResumePlan is what planResume plans for a creating row with no
// change in config.
func unprovenResumePlan(t *testing.T, read resource.ReadResponse) tfsdk.Plan {
	t.Helper()
	plan := tfsdk.Plan(read.State)
	for _, name := range []string{nameState, "uid"} {
		if _, has := plan.Schema.GetAttributes()[name]; !has {
			continue
		}
		if d := plan.SetAttribute(t.Context(), path.Root(name), types.StringUnknown()); d.HasError() {
			t.Fatal(d)
		}
	}
	return plan
}

func checkUnprovenResume(t *testing.T, base unprovenKind, shape string) {
	resume := prepareUnprovenResume(t, base)
	id := resume.platform.sent[0]
	resume.activate()
	resume.platform.readAs(shape)
	plan := unprovenResumePlan(t, resume.read)
	req := resource.UpdateRequest{State: resume.read.State, Plan: plan, Private: resume.read.Private}
	resp := resource.UpdateResponse{State: tfsdk.State(plan), Private: resume.read.Private}
	before := len(resume.platform.sent)
	resume.r.Update(t.Context(), req, &resp)
	deletes, writes := resume.platform.sends()
	if deletes != 0 || writes != 0 || len(resume.platform.sent) != before {
		t.Fatalf("the resume sent %d deletes, %d writes and %d creates: %v",
			deletes, writes, len(resume.platform.sent)-before, resp.Diagnostics)
	}
	if shape == namesIt {
		if resp.Diagnostics.HasError() || priorState(t.Context(), resp.State) != "active" {
			t.Fatalf("a body naming the generated id didn't finish the resume: state %q, %v",
				priorState(t.Context(), resp.State), resp.Diagnostics)
		}
		return
	}
	checkRefusedUnprovenState(t, resume.read.State, resp.State, resp.Diagnostics)
	if heldMarker(t, resp.Private) == "" || heldUID(t.Context(), resp.Private) != "" {
		t.Errorf("the refused resume changed the record or held uid %q", heldUID(t.Context(), resp.Private))
	}
	containsAll(t, "the refusal", diagText(resp.Diagnostics), "Reading it before the update found one that names no ID",
		"The update sent nothing", "terraform state rm <address>", "terraform import <address> "+resume.kind.importPrefix+"<generated-id>")
	hidesUnprovenID(t, diagText(resp.Diagnostics), id)
}

// hidesUnprovenID fails when a diagnostic prints the generated ID no UID proves:
// anyone who read it could create an object under it before the next refresh.
func hidesUnprovenID(t *testing.T, text, id string) {
	t.Helper()
	if strings.Contains(text, id) {
		t.Errorf("the diagnostic prints the unproven id %q:\n%s", id, text)
	}
	if !strings.Contains(text, "`terraform state show <address>` gives it") {
		t.Errorf("the diagnostic doesn't say where to find the id:\n%s", text)
	}
}

package provider

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const (
	namedOurUID   = "00000000-0000-4000-8000-0000000000cc"
	namedOtherUID = "00000000-0000-4000-8000-0000000000dd"
)

// namedKind is a kind without tags, so only its UID ties a row to an object.
type namedKind struct {
	name  string
	build func(meta *Meta) resource.Resource
	set   map[string]tftypes.Value
	// importPrefix is what the import ID puts before the object's ID.
	importPrefix string
	body         func(id string) map[string]any
	takesToken   bool
}

func namedKinds() []namedKind {
	pool := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"size": tftypes.Number}}
	return []namedKind{
		{
			name: nameProject, takesToken: true, importPrefix: "org-ml/",
			build: func(meta *Meta) resource.Resource { return withMeta(&projectResource{}, meta) },
			set:   map[string]tftypes.Value{"organization_id": str("org-ml"), "region": str("local")},
			body: func(id string) map[string]any {
				body := projectBody("active", "", "")
				body["id"], body["uid"] = id, namedOurUID
				body["selfLink"] = "/v1/regions/global/organizations/org-ml/projects/" + id
				return body
			},
		},
		{
			name: fileStoreKind, takesToken: true, importPrefix: "test/elsewhere/",
			build: func(meta *Meta) resource.Resource { return withMeta(&fileStoreResource{}, meta) },
			set:   fileStorePlan(nil),
			body: func(id string) map[string]any {
				body := fileStoreBody("active")
				body["id"], body["uid"] = id, namedOurUID
				body["selfLink"] = "/v1/regions/test/projects/elsewhere/storage/file-stores/" + id
				return body
			},
		},
		{
			name: instanceGroupKind, importPrefix: "test/elsewhere/",
			build: func(meta *Meta) resource.Resource { return withMeta(&instanceGroupResource{}, meta) },
			set: map[string]tftypes.Value{
				"cluster_type": str("/v1/regions/test/compute/cluster-types/test"), "region": str("test"), "project": str("elsewhere"),
				"node_pool": tftypes.NewValue(tftypes.Map{ElementType: pool}, map[string]tftypes.Value{
					"workers": tftypes.NewValue(pool, map[string]tftypes.Value{"size": tftypes.NewValue(tftypes.Number, 1)}),
				}),
			},
			body: func(id string) map[string]any {
				return map[string]any{
					"id": id, "uid": namedOurUID, "state": "active",
					"clusterType": "/v1/regions/test/compute/cluster-types/test",
					"nodePools":   []any{map[string]any{"nodePool": "workers", "desiredCount": 1}},
					"selfLink":    "/v1/regions/test/projects/elsewhere/compute/instance-groups/" + id,
				}
			},
		},
	}
}

// state is the kind's row with these attributes changed.
func (k namedKind) state(t *testing.T, with map[string]tftypes.Value) tfsdk.State {
	t.Helper()
	set := map[string]tftypes.Value{}
	for _, values := range []map[string]tftypes.Value{k.set, with} {
		for name, v := range values {
			set[name] = v
		}
	}
	raw, s := testValue(t, k.build(&Meta{}), set)
	return tfsdk.State{Raw: raw, Schema: s.Schema}
}

// What a read of the object answers.
const (
	namesIt               = "names it"
	namesNoIDNorSelfLink  = "names no id and has no self link"
	namesItOnlyBySelfLink = "names it only by its self link"
	answersNotFound       = "answers 404"
	objectReadFails       = "read fails"
	readFailsAfterCreate  = "answers 404 until the create, then read fails"
)

// namedPlatform returns the same object for any requested ID. It creates the
// object but returns 502.
type namedPlatform struct {
	t    *testing.T
	kind namedKind

	mu      sync.Mutex
	shape   string
	created []string
	reads   int
	deletes int
	writes  int
}

func (p *namedPlatform) serve(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	last := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	reply := func(status int, body map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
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
		p.created = append(p.created, sent.ID)
		reply(http.StatusBadGateway, projectError(http.StatusBadGateway, "BAD_GATEWAY", "upstream went away"))
	case r.Method == http.MethodDelete:
		p.deletes++
		p.shape = answersNotFound
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPatch || r.Method == http.MethodPut:
		p.writes++
		reply(http.StatusOK, p.shaped(last))
	case r.URL.Path == "/v1/regions":
		reply(http.StatusOK, map[string]any{"regions": []map[string]any{region("local", true), region("test", true)}})
	case !strings.HasPrefix(last, "named-") && !strings.HasPrefix(last, "tf-"):
		reply(http.StatusOK, holdsBody(last, []any{}))
	case p.shape == objectReadFails || p.shape == readFailsAfterCreate && len(p.created) != 0:
		reply(http.StatusInternalServerError, projectError(http.StatusInternalServerError, "INTERNAL", "read failed"))
	case p.shape == answersNotFound || p.shape == readFailsAfterCreate:
		reply(http.StatusNotFound, projectError(http.StatusNotFound, "NOT_FOUND", "not found"))
	default:
		p.reads++
		reply(http.StatusOK, p.shaped(last))
	}
}

func (p *namedPlatform) shaped(id string) map[string]any {
	body := p.kind.body(id)
	switch p.shape {
	case namesNoIDNorSelfLink:
		delete(body, "id")
		delete(body, "selfLink")
		body["uid"] = namedOtherUID
	case namesItOnlyBySelfLink:
		delete(body, "id")
		body["uid"] = namedOtherUID
	}
	return body
}

func (p *namedPlatform) readAs(shape string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.shape = shape
}

func (p *namedPlatform) sends() (deletes, writes int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.deletes, p.writes
}

func newNamedPlatform(t *testing.T, kind namedKind, shape string) (resource.Resource, *namedPlatform) {
	t.Helper()
	platform := &namedPlatform{t: t, kind: kind, shape: shape}
	server := httptest.NewServer(http.HandlerFunc(platform.serve))
	t.Cleanup(server.Close)
	return kind.build(testClusterMeta(t, server.URL, time.Minute)), platform
}

func eachNamedShape(t *testing.T, check func(t *testing.T, kind namedKind, shape string)) {
	t.Helper()
	for _, kind := range namedKinds() {
		for _, shape := range []string{namesIt, namesNoIDNorSelfLink, namesItOnlyBySelfLink, answersNotFound, objectReadFails} {
			t.Run(kind.name+"/"+shape, func(t *testing.T) {
				t.Parallel()
				check(t, kind, shape)
			})
		}
	}
}

const namedRowID = "named-by-hand"

// TestALostCreateSavesNoRow loses both the create response and the subsequent
// read. The provider must report the unknown outcome without saving a row.
// Without a UID, a later replacement or destroy could target a different
// object that reused the ID.
func TestALostCreateSavesNoRow(t *testing.T) {
	t.Parallel()
	for _, kind := range namedKinds() {
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			r, platform := newNamedPlatform(t, kind, readFailsAfterCreate)
			resp := createNamed(t, r, kind.state(t, map[string]tftypes.Value{"id": str(namedRowID)}))
			if !resp.Diagnostics.HasError() || !resp.State.Raw.IsNull() || heldUID(t.Context(), resp.Private) != "" {
				t.Fatalf("a create nobody confirmed left state %v and uid %q: %v", resp.State.Raw, heldUID(t.Context(), resp.Private), resp.Diagnostics)
			}
			if len(platform.created) == 0 || platform.created[0] != namedRowID {
				t.Errorf("creates sent %v, want %q", platform.created, namedRowID)
			}
		})
	}
}

// TestAnUnreadableNameGetsNoCreate checks that a failed lookup prevents
// creation because the name may already be in use.
func TestAnUnreadableNameGetsNoCreate(t *testing.T) {
	t.Parallel()
	for _, kind := range namedKinds() {
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			r, platform := newNamedPlatform(t, kind, objectReadFails)
			resp := createNamed(t, r, kind.state(t, map[string]tftypes.Value{"id": str(namedRowID)}))
			if !resp.Diagnostics.HasError() || !resp.State.Raw.IsNull() {
				t.Fatalf("an unreadable name left state %v: %v", resp.State.Raw, resp.Diagnostics)
			}
			if len(platform.created) != 0 {
				t.Errorf("creates sent %v, want none", platform.created)
			}
		})
	}
}

// The next apply finds the object under the ID derived from the same token, and
// takes it over without a second create.
func TestTheNextApplyFindsALostCreateByItsDerivedID(t *testing.T) {
	t.Parallel()
	for _, kind := range namedKinds() {
		if !kind.takesToken {
			continue
		}
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			r, platform := newNamedPlatform(t, kind, readFailsAfterCreate)
			plan := kind.state(t, map[string]tftypes.Value{
				"id": tftypes.NewValue(tftypes.String, nil), createTokenAttribute: str("found-by-its-derived-id"),
			})
			lost := createNamed(t, r, plan)
			if !lost.Diagnostics.HasError() || !lost.State.Raw.IsNull() {
				t.Fatalf("the lost create left state %v: %v", lost.State.Raw, lost.Diagnostics)
			}
			sent := len(platform.created)
			if sent == 0 {
				t.Fatalf("the first apply sent no create: %v", lost.Diagnostics)
			}
			platform.readAs(namesIt)
			found := createNamed(t, r, plan)
			if found.Diagnostics.HasError() || heldUID(t.Context(), found.Private) != namedOurUID {
				t.Fatalf("the next apply holds uid %q, want %q: %v", heldUID(t.Context(), found.Private), namedOurUID, found.Diagnostics)
			}
			if id := stateID(t, found.State); id != platform.created[0] || !strings.HasPrefix(id, "tf-") {
				t.Errorf("state holds id %q, want the derived %q", id, platform.created[0])
			}
			if _, writes := platform.sends(); len(platform.created) != sent || writes != 0 {
				t.Errorf("the takeover sent %d creates and %d updates", len(platform.created)-sent, writes)
			}
		})
	}
}

func createNamed(t *testing.T, r resource.Resource, plan tfsdk.State) resource.CreateResponse {
	t.Helper()
	resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(plan.Raw.Type(), nil), Schema: plan.Schema}}
	freshPrivate(t, &resp.Private, nil)
	r.Create(t.Context(), resource.CreateRequest{Plan: tfsdk.Plan(plan), Config: tfsdk.Config(plan)}, &resp)
	return resp
}

// TestARowWithoutAUIDSendsNoDelete checks that a read by ID alone can't
// authorize deletion. Both delete and update must skip writes and provide
// import instructions.
func TestARowWithoutAUIDSendsNoDelete(t *testing.T) {
	t.Parallel()
	eachNamedShape(t, func(t *testing.T, kind namedKind, shape string) {
		r, platform := newNamedPlatform(t, kind, shape)
		state := kind.state(t, map[string]tftypes.Value{"id": str(namedRowID)})
		req, resp := resource.DeleteRequest{State: state}, resource.DeleteResponse{State: state}
		freshPrivate(t, &req.Private, nil)
		freshPrivate(t, &resp.Private, nil)
		r.Delete(t.Context(), req, &resp)
		if deletes, writes := platform.sends(); deletes != 0 || writes != 0 {
			t.Fatalf("sent %d deletes and %d updates for a row without a UID", deletes, writes)
		}
		if shape == answersNotFound {
			return // Nothing is left to delete, so the row may go.
		}
		if !resp.Diagnostics.HasError() || !resp.State.Raw.Equal(state.Raw) {
			t.Fatalf("the refused delete changed state to %v: %v", resp.State.Raw, resp.Diagnostics)
		}
	})
}

func TestARowWithoutAUIDSendsNoUpdate(t *testing.T) {
	t.Parallel()
	eachNamedShape(t, func(t *testing.T, kind namedKind, shape string) {
		r, platform := newNamedPlatform(t, kind, shape)
		state := kind.state(t, map[string]tftypes.Value{"id": str(namedRowID)})
		resp := updateNamed(t, r, state, "")
		if deletes, writes := platform.sends(); deletes != 0 || writes != 0 {
			t.Fatalf("sent %d deletes and %d updates for a row without a UID", deletes, writes)
		}
		if !resp.Diagnostics.HasError() {
			t.Fatal("an update of a row without a UID wasn't refused")
		}
	})
}

// updateNamed renames the object of a row that holds uid.
func updateNamed(t *testing.T, r resource.Resource, state tfsdk.State, uid string) resource.UpdateResponse {
	t.Helper()
	plan := tfsdk.Plan(state)
	if d := plan.SetAttribute(t.Context(), path.Root("display_name"), "renamed"); d.HasError() {
		t.Fatal(d)
	}
	// The framework starts an update's state from the plan.
	req, resp := resource.UpdateRequest{State: state, Plan: plan}, resource.UpdateResponse{State: tfsdk.State(plan)}
	if uid == "" {
		freshPrivate(t, &req.Private, nil)
		freshPrivate(t, &resp.Private, nil)
	} else {
		setHeldUID(t, &req.Private, uid)
		setHeldUID(t, &resp.Private, uid)
	}
	r.Update(t.Context(), req, &resp)
	return resp
}

// TestARowWithoutAUIDStaysUnboundOnRefresh checks that refresh can't bind an
// existing row without a UID.
func TestARowWithoutAUIDStaysUnboundOnRefresh(t *testing.T) {
	t.Parallel()
	eachNamedShape(t, func(t *testing.T, kind namedKind, shape string) {
		r, _ := newNamedPlatform(t, kind, shape)
		state := kind.state(t, map[string]tftypes.Value{"id": str(namedRowID)})
		resp := readNamedRow(t, r, state, false)
		if held := heldUID(t.Context(), resp.Private); held != "" {
			t.Errorf("the refresh bound the row to %q", held)
		}
		if shape == answersNotFound {
			if !resp.State.Raw.IsNull() || resp.Diagnostics.HasError() {
				t.Errorf("a 404 kept the row: %v", resp.Diagnostics)
			}
			return
		}
		if !resp.State.Raw.Equal(state.Raw) || len(resp.Diagnostics) == 0 {
			t.Errorf("the refresh changed state to %v without a word: %v", resp.State.Raw, resp.Diagnostics)
		}
	})
}

// TestAnImportBindsWhatItReads checks that an explicit import authorizes the
// first refresh to bind the object it reads.
func TestAnImportBindsWhatItReads(t *testing.T) {
	t.Parallel()
	for _, kind := range namedKinds() {
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			r, _ := newNamedPlatform(t, kind, namesNoIDNorSelfLink)
			// Import supplies the ID and scope. For projects,
			// it supplies no region.
			with := map[string]tftypes.Value{"id": str(namedRowID)}
			if kind.name == nameProject {
				with["region"] = tftypes.NewValue(tftypes.String, nil)
			}
			resp := readNamedRow(t, r, kind.state(t, with), true)
			if resp.Diagnostics.HasError() {
				t.Fatalf("the import's refresh was refused: %v", resp.Diagnostics)
			}
			if got, held := stateID(t, resp.State), heldUID(t.Context(), resp.Private); got != namedRowID || held != namedOtherUID {
				t.Errorf("imported ID %q with uid %q, want %q with %q", got, held, namedRowID, namedOtherUID)
			}
		})
	}
}

func readNamedRow(t *testing.T, r resource.Resource, state tfsdk.State, importing bool) resource.ReadResponse {
	t.Helper()
	req := resource.ReadRequest{State: state}
	freshPrivate(t, &req.Private, nil)
	if importing {
		if ds := importingKey.set(t.Context(), req.Private, true); ds.HasError() {
			t.Fatal(ds)
		}
	}
	resp := resource.ReadResponse{State: state, Private: req.Private}
	r.Read(t.Context(), req, &resp)
	return resp
}

// heldNamedRow is a row bound to the object, whose reads change from the second on.
func heldNamedRow(t *testing.T, kind namedKind, change func(body map[string]any)) (resource.Resource, *namedPlatform, tfsdk.State) {
	t.Helper()
	r, platform := newNamedPlatform(t, kind, namesIt)
	original := kind.body
	platform.kind.body = func(id string) map[string]any {
		body := original(id)
		if platform.reads > 1 {
			change(body)
		}
		return body
	}
	state := kind.state(t, map[string]tftypes.Value{"id": str(namedRowID)})
	if d := state.SetAttribute(t.Context(), path.Root("uid"), types.StringValue(namedOurUID)); d.HasError() {
		t.Fatal(d)
	}
	return r, platform, state
}

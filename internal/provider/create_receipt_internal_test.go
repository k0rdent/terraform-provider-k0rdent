package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestCreateSuccessWithUnavailableReadbackRequiresReceiptIdentity(t *testing.T) {
	t.Parallel()
	for _, receipt := range []createAnswer{{}, {id: "planned"}} {
		reads := 0
		s := createSubmission{c: convergingCreate{
			key: createKey{id: "planned"}, kind: "resource", resourceName: ResourceName("resource"),
			importID: func(id string) string { return id },
			lookup: func(context.Context, string) createLookup {
				reads++
				return createLookup{err: errors.New("readback unavailable")}
			},
		}}
		receipt.resp = &http.Response{StatusCode: http.StatusCreated, Status: "201 Created"}
		outcome, done := s.answer(t.Context(), receipt)
		if !done || outcome.outcome != createFailed || reads != 1 || !s.diags.HasError() {
			t.Fatalf("receipt id %q: create finished=%t, outcome=%v, readbacks=%d, diagnostics=%v",
				receipt.id, done, outcome.outcome, reads, s.diags)
		}
	}
}

const (
	bodyPlantedUID = "00000000-0000-4000-8000-0000000000aa"
	bodyOwnUID     = "00000000-0000-4000-8000-0000000000bb"
)

// bodyReceiptKind is one resource whose create goes through the shared success
// path, with the configuration it needs and the active object a read returns.
type bodyReceiptKind struct {
	name    string
	make    func(*Meta) resource.Resource
	options map[string]tftypes.Value
	object  map[string]any
	// tags is the field the kind carries a create token in, empty for a kind
	// without tags.
	tags string
}

// derivesID is a kind with a `create_token`.
func (k bodyReceiptKind) derivesID() bool { return k.name != instanceGroupKind }

// proves indicates whether a read can identify the object created under id.
// For resources without tags, the only evidence is the ID
// derived from the token.
func (k bodyReceiptKind) proves(id tftypes.Value) bool {
	return k.tags != "" || id.IsNull() && k.derivesID()
}

func bodyReceiptKinds(t *testing.T) []bodyReceiptKind {
	t.Helper()
	network := &networkResource{}
	pools, err := poolMap(t, map[string]attr.Value{"workers": types.Int64Value(1)}).ToTerraformValue(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return []bodyReceiptKind{
		{name: "network", make: func(m *Meta) resource.Resource { return withMeta(&networkResource{}, m) },
			options: map[string]tftypes.Value{
				"evpn": nestedValue(t, network, "evpn", map[string]tftypes.Value{"service_type": str("l3vpn")}),
			},
			object: map[string]any{"type": "evpn", "evpn": map[string]any{"type": "l3vpn"}}, tags: "tags"},
		{name: "security group", make: func(m *Meta) resource.Resource {
			return withMeta(&securityGroupResource{}, m)
		},
			object: map[string]any{"rules": map[string]any{"ingress": []any{}, "egress": []any{}}}, tags: "tags"},
		{name: "subnet", make: func(m *Meta) resource.Resource { return withMeta(&subnetResource{}, m) },
			options: map[string]tftypes.Value{
				"network": str("n1"), "address_pool": str("/v1/regions/test/networking/address-pools/tenant"),
				"prefix_length": tftypes.NewValue(tftypes.Number, 24),
			},
			object: map[string]any{"prefixLength": 24, "addressPool": "/v1/regions/test/networking/address-pools/tenant"},
			tags:   "tags"},
		{name: "VPC peering", make: func(m *Meta) resource.Resource { return withMeta(&vpcPeeringResource{}, m) },
			options: map[string]tftypes.Value{"vpc": str("near"), "remote_vpc": str("far")},
			object:  map[string]any{"localVpc": "near", "remoteVpc": "far"}, tags: "tags"},
		{name: "file store", make: func(m *Meta) resource.Resource { return withMeta(&fileStoreResource{}, m) },
			options: map[string]tftypes.Value{"share_type": str("nfs"), "capacity_gib": tftypes.NewValue(tftypes.Number, 100)},
			object:  map[string]any{"shareType": "nfs", "capacityGiB": 100, "etag": "e1", "reconciling": false}},
		{name: "instance group", make: func(m *Meta) resource.Resource {
			return withMeta(&instanceGroupResource{}, m)
		},
			options: map[string]tftypes.Value{"cluster_type": str("/v1/regions/test/compute/cluster-types/test"), nameNodePool: pools},
			object: map[string]any{"clusterType": "/v1/regions/test/compute/cluster-types/test",
				"nodePools": []any{map[string]any{"nodePool": "workers", "desiredCount": 1}}}},
	}
}

// bodyReceiptPlatform answers every create with receipt and every read with
// what readback returns for the id read and the tags the last create sent.
type bodyReceiptPlatform struct {
	t        *testing.T
	receipt  func(id string) (status int, body string)
	readback func(read int, id string, sent map[string]any) (status int, body map[string]any)

	mu           sync.Mutex
	posts, reads int
	sent         map[string]any
}

func (p *bodyReceiptPlatform) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	id := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
	switch req.Method {
	case http.MethodPost:
		p.posts++
		var body struct {
			ID   string         `json:"id"`
			Tags map[string]any `json:"tags"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			p.t.Errorf("create body: %v", err)
		}
		id, p.sent = body.ID, body.Tags
		status, answer := p.receipt(id)
		if strings.HasPrefix(answer, "{") {
			w.Header().Set("Content-Type", "application/json")
		} else {
			w.Header().Set("Content-Type", "text/plain")
		}
		w.WriteHeader(status)
		if _, err := w.Write([]byte(answer)); err != nil {
			p.t.Errorf("write: %v", err)
		}
	case http.MethodGet:
		// A read before the create finds nothing.
		status, object := http.StatusNotFound, map[string]any(nil)
		if p.posts > 0 {
			p.reads++
			status, object = p.readback(p.reads, id, p.sent)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if object == nil {
			object = map[string]any{"error": map[string]any{"code": status, "message": "not found"}}
		}
		setReceiptLink(req, id, object)
		if err := json.NewEncoder(w).Encode(object); err != nil {
			p.t.Errorf("write: %v", err)
		}
	default:
		p.t.Errorf("unexpected request %s %s", req.Method, req.URL)
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// activeAs is the kind's active object under id, with uid (none when empty)
// and tags.
func (k bodyReceiptKind) activeAs(id, uid string, tags map[string]any) map[string]any {
	out := map[string]any{"id": id, "state": "active"}
	for name, v := range k.object {
		out[name] = v
	}
	if uid != "" {
		out["uid"] = uid
	}
	if k.tags != "" && tags != nil {
		out[k.tags] = tags
	}
	return out
}

type bodyReceiptResult struct {
	// stored is any row in state, adopted a row that took what the read found.
	stored, adopted bool
	errors          string
	posts, reads    int
}

func (k bodyReceiptKind) create(t *testing.T, id tftypes.Value, p *bodyReceiptPlatform) bodyReceiptResult {
	t.Helper()
	p.t = t
	server := httptest.NewServer(p)
	defer server.Close()
	r := k.make(testClusterMeta(t, server.URL, time.Minute))
	values := map[string]tftypes.Value{"id": id, "region": str("test"), "project": str("elsewhere")}
	for name, value := range k.options {
		values[name] = value
	}
	if id.IsNull() {
		values[createTokenAttribute] = str("durable-token")
	}
	raw, schema := testValue(t, r, values)
	req := resource.CreateRequest{
		Plan:   tfsdk.Plan{Raw: raw, Schema: schema.Schema},
		Config: tfsdk.Config{Raw: raw, Schema: schema.Schema},
	}
	resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(raw.Type(), nil), Schema: schema.Schema}}
	freshPrivate(t, &resp.Private, nil)
	r.Create(t.Context(), req, &resp)
	p.mu.Lock()
	defer p.mu.Unlock()
	errs := ""
	for _, d := range resp.Diagnostics.Errors() {
		errs += d.Summary() + ": " + d.Detail() + "\n"
	}
	got := bodyReceiptResult{stored: !resp.State.Raw.IsNull(), errors: errs, posts: p.posts, reads: p.reads}
	if got.stored {
		var state types.String
		resp.Diagnostics.Append(resp.State.GetAttribute(t.Context(), path.Root(nameState), &state)...)
		got.adopted = state.ValueString() == "active"
	}
	return got
}

// bodyReceiptShapes are 2xx create answers that don't name both the object's ID
// and UID. "uid only" names the planted object's UID, which without the ID is
// no receipt either.
var bodyReceiptShapes = []struct {
	name   string
	answer func(id string) string
}{
	{"id only", func(id string) string { return `{"id":"` + id + `"}` }},
	{"uid only", func(string) string { return `{"uid":"` + bodyPlantedUID + `"}` }},
	{"empty object", func(string) string { return `{}` }},
	{"text/plain", func(string) string { return "created" }},
}

var bodyReceiptIDs = []struct {
	name string
	id   tftypes.Value
}{
	{"configured id", str("planned")},
	{"derived id", tftypes.NewValue(tftypes.String, nil)},
}

// plantedTags are what an object someone else made under the id carries.
var plantedTags = []struct {
	name string
	tags map[string]any
}{
	{"no token", map[string]any{"owner": "someone-else"}},
	{"another token", map[string]any{"owner": "someone-else", createTokenTag(): "0123456789abcdef0123456789abcdef"}},
}

// An answer that names no UID proves nothing about what a read finds under
// the id, so an object someone else made there is never taken over.
func TestCreateReceiptWithoutUIDDoesNotAdoptAPlantedObjectWithBodyIDProof(t *testing.T) {
	t.Parallel()
	for _, kind := range bodyReceiptKinds(t) {
		for _, shape := range bodyReceiptShapes {
			for _, id := range bodyReceiptIDs {
				// The derived ID is the only proof for a kind without tags. The
				// recovery test covers it.
				if id.id.IsNull() && kind.tags == "" {
					continue
				}
				for _, plant := range plantedTags {
					t.Run(strings.Join([]string{kind.name, shape.name, id.name, plant.name}, "/"), func(t *testing.T) {
						t.Parallel()
						checkReceiptDoesNotAdoptPlanted(t, kind, shape.answer, id.id, plant.tags)
					})
				}
			}
		}
	}
}

func checkReceiptDoesNotAdoptPlanted(t *testing.T, kind bodyReceiptKind, answer func(string) string, id tftypes.Value, tags map[string]any) {
	t.Helper()
	got := kind.create(t, id, &bodyReceiptPlatform{
		receipt: func(id string) (int, string) { return http.StatusCreated, answer(id) },
		readback: func(_ int, id string, _ map[string]any) (int, map[string]any) {
			return http.StatusOK, kind.activeAs(id, bodyPlantedUID, tags)
		},
	})
	if got.stored || got.errors == "" || got.posts != 1 {
		t.Fatalf("stored=%t after %d creates and %d reads, errors:\n%s", got.stored, got.posts, got.reads, got.errors)
	}
}

// The cluster create goes through the same success path with its own reads.
func TestClusterCreateReceiptWithoutUIDDoesNotAdoptAPlantedObjectWithBodyIDProof(t *testing.T) {
	t.Parallel()
	for name, token := range map[string][]string{"configured id": nil, "create_token": {"durable-token"}} {
		for _, shape := range bodyReceiptShapes {
			for _, own := range []bool{false, true} {
				title := strings.Join([]string{shape.name, name,
					map[bool]string{true: "its own object", false: "planted object"}[own]}, "/")
				t.Run(title, func(t *testing.T) {
					t.Parallel()
					checkClusterReceiptAdoptsOnlyItsOwn(t, token, shape.answer, own)
				})
			}
		}
	}
}

func checkClusterReceiptAdoptsOnlyItsOwn(t *testing.T, token []string, receipt func(string) string, own bool) {
	t.Helper()
	api := newClusterAPI(t)
	api.answer = func(_ int, id string, w http.ResponseWriter) bool {
		answer := receipt(id)
		if !strings.HasPrefix(answer, "{") {
			w.Header().Set("Content-Type", "text/plain")
		}
		if !own {
			// What reads back under the id carries no token from this create.
			api.tags[id] = map[string]string{"owner": "someone-else"}
		}
		w.WriteHeader(http.StatusCreated)
		if _, err := w.Write([]byte(answer)); err != nil {
			t.Errorf("write: %v", err)
		}
		return true
	}
	resp := createCluster(t, api.serve(), "planned", token...)
	api.mu.Lock()
	defer api.mu.Unlock()
	stored := !resp.State.Raw.IsNull()
	if own && (!stored || resp.Diagnostics.HasError()) || !own && (stored || !resp.Diagnostics.HasError()) ||
		len(api.sent) != 1 {
		t.Fatalf("stored=%t after creates %v: %v", stored, api.sent, resp.Diagnostics)
	}
}

// A create answer with a UID is only as good as a read that confirms it.
func TestCreateReadbackWithoutUIDIsNotAdoptedWithBodyIDProof(t *testing.T) {
	t.Parallel()
	for _, kind := range bodyReceiptKinds(t) {
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			got := kind.create(t, str("planned"), &bodyReceiptPlatform{
				receipt: func(id string) (int, string) {
					return http.StatusCreated, `{"id":"` + id + `","uid":"` + bodyOwnUID + `"}`
				},
				readback: func(_ int, id string, sent map[string]any) (int, map[string]any) {
					return http.StatusOK, kind.activeAs(id, "", sent)
				},
			})
			if got.adopted || got.errors == "" || got.posts != 1 {
				t.Fatalf("adopted=%t after %d creates and %d reads, errors:\n%s", got.adopted, got.posts, got.reads, got.errors)
			}
		})
	}
}

// A create whose answer names no UID still recovers what it made when the read
// proves it. After a first read answers 404, the fixed ID lets the resend
// claim or create it in the same apply.
func TestCreateReceiptWithoutUIDRecoversItsOwnObjectWithBodyIDProof(t *testing.T) {
	t.Parallel()
	for _, kind := range bodyReceiptKinds(t) {
		for _, id := range bodyReceiptIDs {
			if !kind.proves(id.id) || id.id.IsNull() && !kind.derivesID() {
				continue
			}
			for _, firstMissing := range []bool{false, true} {
				name := kind.name + "/" + id.name
				if firstMissing {
					name += "/first read 404"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					checkReceiptRecoversItsOwn(t, kind, id.id, firstMissing)
				})
			}
		}
	}
}

func checkReceiptRecoversItsOwn(t *testing.T, kind bodyReceiptKind, id tftypes.Value, firstMissing bool) {
	t.Helper()
	got := kind.create(t, id, &bodyReceiptPlatform{
		receipt: func(id string) (int, string) { return http.StatusCreated, `{"id":"` + id + `"}` },
		readback: func(read int, id string, sent map[string]any) (int, map[string]any) {
			// Both the recovery lookup and the fresh resend check must see absence.
			if firstMissing && read <= 2 {
				return http.StatusNotFound, nil
			}
			return http.StatusOK, kind.activeAs(id, bodyOwnUID, sent)
		},
	})
	wantPosts := 1
	if firstMissing {
		wantPosts = 2
	}
	if !got.adopted || got.errors != "" || got.posts != wantPosts {
		t.Fatalf("adopted=%t after %d creates and %d reads, errors:\n%s", got.adopted, got.posts, got.reads, got.errors)
	}
}

// A lost answer's read that proves the object is this create's still has to
// name its UID, whatever proved it: nothing is recorded, not even a row the
// wait refuses later.
func TestALostAnswerReadbackWithoutUIDRecordsNothingWithBodyIDProof(t *testing.T) {
	t.Parallel()
	for _, kind := range bodyReceiptKinds(t) {
		for _, id := range bodyReceiptIDs {
			if id.id.IsNull() && !kind.derivesID() {
				continue
			}
			t.Run(kind.name+"/"+id.name, func(t *testing.T) {
				t.Parallel()
				got := kind.create(t, id.id, &bodyReceiptPlatform{
					receipt: func(id string) (int, string) { return http.StatusCreated, `{"id":"` + id + `"}` },
					readback: func(_ int, id string, sent map[string]any) (int, map[string]any) {
						return http.StatusOK, kind.activeAs(id, "", sent)
					},
				})
				if got.stored || got.errors == "" || got.posts != 1 {
					t.Fatalf("stored=%t after %d creates and %d reads, errors:\n%s", got.stored, got.posts, got.reads, got.errors)
				}
			})
		}
	}
}

// timeoutKinds are the kinds whose 504 can name the ID it committed, with the
// metadata key that names it.
var timeoutKinds = map[string]string{
	"security group": "securityGroupId", "file store": "fileStoreId", "instance group": "instanceGroupId",
}

func bodyNamedTimeoutReceipt(key string) func(id string) (int, string) {
	return func(id string) (int, string) {
		return http.StatusGatewayTimeout,
			`{"error":{"code":504,"message":"timed out","details":[{"metadata":{"` + key + `":"` + id + `"}}]}}`
	}
}

// namedTimeoutRead is how the reads after a 504 naming the ID answer.
type namedTimeoutRead struct {
	name     string
	own      bool
	readback func(k bodyReceiptKind, read int, id string, sent map[string]any) (int, map[string]any)
}

var namedTimeoutPlanted = map[string]any{"owner": "someone-else"}

var namedTimeoutReads = []namedTimeoutRead{
	{"own", true, func(k bodyReceiptKind, _ int, id string, sent map[string]any) (int, map[string]any) {
		return http.StatusOK, k.activeAs(id, bodyOwnUID, sent)
	}},
	{"own after a 404", true, func(k bodyReceiptKind, read int, id string, sent map[string]any) (int, map[string]any) {
		if read == 1 {
			return http.StatusNotFound, nil
		}
		return http.StatusOK, k.activeAs(id, bodyOwnUID, sent)
	}},
	{"planted", false, func(k bodyReceiptKind, _ int, id string, _ map[string]any) (int, map[string]any) {
		return http.StatusOK, k.activeAs(id, bodyPlantedUID, namedTimeoutPlanted)
	}},
	{"planted after a 404", false, func(k bodyReceiptKind, read int, id string, _ map[string]any) (int, map[string]any) {
		if read == 1 {
			return http.StatusNotFound, nil
		}
		return http.StatusOK, k.activeAs(id, bodyPlantedUID, namedTimeoutPlanted)
	}},
	{"another id", false, func(k bodyReceiptKind, _ int, _ string, _ map[string]any) (int, map[string]any) {
		return http.StatusOK, k.activeAs("someone-elses", bodyPlantedUID, namedTimeoutPlanted)
	}},
}

// A 504 naming the ID names no UID, so it binds only an object a read proves
// is this create's: the token it sent, or the ID its token derives. The read may
// answer 404 until the slow workflow makes the object, so a read after the
// wait counts too.
func TestA504NamingTheIDBindsOnlyAProvenObjectWithBodyIDProof(t *testing.T) {
	t.Parallel()
	for _, kind := range bodyReceiptKinds(t) {
		key := timeoutKinds[kind.name]
		if key == "" {
			continue
		}
		for _, id := range bodyReceiptIDs {
			if id.id.IsNull() && !kind.derivesID() {
				continue
			}
			// Without tags only a derived ID proves anything, and an object
			// under it is this create's whatever else it carries.
			provable := kind.proves(id.id)
			for _, read := range namedTimeoutReads {
				if kind.tags == "" && id.id.IsNull() && strings.HasPrefix(read.name, "planted") {
					continue
				}
				t.Run(strings.Join([]string{kind.name, id.name, read.name}, "/"), func(t *testing.T) {
					t.Parallel()
					checkNamedTimeout(t, kind, key, id.id, read, provable)
				})
			}
		}
	}
}

func checkNamedTimeout(t *testing.T, kind bodyReceiptKind, key string, id tftypes.Value, read namedTimeoutRead, provable bool) {
	t.Helper()
	got := kind.create(t, id, &bodyReceiptPlatform{
		receipt: bodyNamedTimeoutReceipt(key),
		readback: func(n int, id string, sent map[string]any) (int, map[string]any) {
			return read.readback(kind, n, id, sent)
		},
	})
	if read.own && provable {
		if !got.adopted || got.errors != "" || got.posts != 1 {
			t.Fatalf("own object not recovered: adopted=%t after %d creates and %d reads, errors:\n%s",
				got.adopted, got.posts, got.reads, got.errors)
		}
		return
	}
	if got.stored || got.adopted || got.errors == "" || got.posts != 1 {
		t.Fatalf("stored=%t adopted=%t after %d creates and %d reads, errors:\n%s",
			got.stored, got.adopted, got.posts, got.reads, got.errors)
	}
}

func TestCreateSuccessRequiresReceiptIdentity(t *testing.T) {
	for _, tc := range []struct {
		name      string
		key       createKey
		lookup    createLookup
		useSDK    bool
		wantAdopt bool
		// wantClaim is set when an earlier run can have made it.
		wantClaim bool
		says      string
	}{
		{
			name:   "configured ID without ownership proof",
			key:    createKey{id: "planned", token: "sent-token"},
			lookup: createLookup{found: true, uid: "existing-uid", state: "active"},
			says:   adoptLine("existing-uid"),
		},
		{
			name:   "derived ID with unavailable readback",
			key:    createKey{id: "derived", derived: true, durableToken: true},
			lookup: createLookup{err: errors.New("readback unavailable")},
			says:   "pass the same `create_token`",
		},
		{
			name:      "derived ID and UID",
			key:       createKey{id: "derived", derived: true, durableToken: true},
			lookup:    createLookup{found: true, uid: "created-uid", state: "active"},
			wantAdopt: true, wantClaim: true,
		},
		{
			name:   "matching token without a UID",
			key:    createKey{id: "planned", token: "sent-token"},
			lookup: createLookup{found: true, token: "sent-token", state: "active"},
			says:   "`adopt_uid` set to its UID",
		},
		{
			name:   "SDK success without ownership proof",
			key:    createKey{id: "planned", token: "sent-token", durableToken: true},
			lookup: createLookup{found: true, uid: "existing-uid", state: "active"},
			useSDK: true,
			says:   adoptLine("existing-uid"),
		},
		{
			name:      "matching token and UID",
			key:       createKey{id: "planned", token: "sent-token"},
			lookup:    createLookup{found: true, uid: "created-uid", token: "sent-token", state: "active"},
			wantAdopt: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			create := convergingCreate{
				key: tc.key, kind: "resource", resourceName: ResourceName("resource"),
				importID: func(id string) string { return id },
				useSDK:   tc.useSDK,
				send: func(context.Context) createAnswer {
					return createAnswer{resp: &http.Response{StatusCode: http.StatusCreated, Status: "201 Created"}}
				},
				lookup: func(_ context.Context, id string) createLookup {
					reads++
					if id != tc.key.id {
						t.Errorf("readback ID = %q, want %q", id, tc.key.id)
					}
					return tc.lookup
				},
			}
			outcome, made, diags := create.run(t.Context())
			wantOutcome, wantMade := createFailed, createdAs{}
			if tc.wantAdopt {
				wantOutcome = createDone
				wantMade = createdAs{id: tc.key.id, uid: tc.lookup.uid, claimed: tc.wantClaim}
			}
			if outcome != wantOutcome || made != wantMade || reads != 1 || diags.HasError() == tc.wantAdopt ||
				!strings.Contains(diagText(diags), tc.says) || strings.Contains(diagText(diags), "terraform import") {
				t.Fatalf("outcome=%v, made=%+v, readbacks=%d, diagnostics=%v", outcome, made, reads, diags)
			}
		})
	}
}

func TestFabricCreatesReconcileAnUnidentifiedReceipt(t *testing.T) {
	tests := []struct {
		name    string
		make    func(*Meta) resource.Resource
		options map[string]tftypes.Value
	}{
		{"security group", func(m *Meta) resource.Resource {
			return withMeta(&securityGroupResource{}, m)
		}, nil},
		{"subnet", func(m *Meta) resource.Resource { return withMeta(&subnetResource{}, m) }, map[string]tftypes.Value{
			"network": str("n1"), "address_pool": str("/v1/regions/test/networking/address-pools/tenant"),
			"prefix_length": tftypes.NewValue(tftypes.Number, 24),
		}},
		{"VPC peering", func(m *Meta) resource.Resource { return withMeta(&vpcPeeringResource{}, m) }, map[string]tftypes.Value{
			"vpc": str("near"), "remote_vpc": str("far"),
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var posts, reads atomic.Int32
			server := httptest.NewServer(absentUntilCreated(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch req.Method {
				case http.MethodPost:
					posts.Add(1)
					w.Header().Set("Content-Type", "text/plain")
					w.WriteHeader(http.StatusCreated)
				case http.MethodGet:
					reads.Add(1)
					w.WriteHeader(http.StatusForbidden)
				default:
					t.Errorf("unexpected method %s", req.Method)
				}
			})))
			defer server.Close()

			r := tc.make(testClusterMeta(t, server.URL, time.Second))
			values := map[string]tftypes.Value{"id": str("planned"), "region": str("test"), "project": str("elsewhere")}
			for name, value := range tc.options {
				values[name] = value
			}
			raw, schema := testValue(t, r, values)
			req := resource.CreateRequest{
				Plan:   tfsdk.Plan{Raw: raw, Schema: schema.Schema},
				Config: tfsdk.Config{Raw: raw, Schema: schema.Schema},
			}
			resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(raw.Type(), nil), Schema: schema.Schema}}
			freshPrivate(t, &resp.Private, nil)
			r.Create(t.Context(), req, &resp)

			if !resp.State.Raw.IsNull() || heldUID(t.Context(), resp.Private) != "" || posts.Load() != 1 ||
				reads.Load() != 1 || !resp.Diagnostics.HasError() ||
				!strings.Contains(diagText(resp.Diagnostics), "`adopt_uid` set to its UID") {
				t.Fatalf("state null=%t, posts=%d, reads=%d, diagnostics=%v",
					resp.State.Raw.IsNull(), posts.Load(), reads.Load(), resp.Diagnostics)
			}
		})
	}
}

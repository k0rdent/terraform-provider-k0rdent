package provider

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	sdk "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
)

const (
	plantedUID = "00000000-0000-4000-8000-0000000000aa"
	ownUID     = "00000000-0000-4000-8000-0000000000bb"
)

// receiptKind is one resource whose create goes through the shared success
// path, with the configuration it needs and the active object a read returns.
type receiptKind struct {
	name    string
	make    func(*Meta) resource.Resource
	options map[string]tftypes.Value
	object  map[string]any
	// tags is the field the kind carries a create token in, empty for a kind
	// without tags.
	tags string
	// randomProof is a kind whose generated id is its only proof, since its
	// create sends no token without a `create_token`.
	randomProof bool
	// durable is a kind with a `create_token` attribute.
	durable bool
	suffix  string
}

func receiptKinds(t *testing.T) []receiptKind {
	t.Helper()
	network := &networkResource{}
	pools, err := poolMap(t, map[string]attr.Value{"workers": types.Int64Value(1)}).ToTerraformValue(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return []receiptKind{
		{name: "network", make: func(m *Meta) resource.Resource { return withMeta(&networkResource{}, m) },
			options: map[string]tftypes.Value{
				"evpn": nestedValue(t, network, "evpn", map[string]tftypes.Value{"service_type": str("l3vpn")}),
			},
			object: map[string]any{"type": "evpn", "evpn": map[string]any{"type": "l3vpn"}}, tags: "tags",
			durable: true, suffix: networkResourceSuffix},
		{name: "security group", make: func(m *Meta) resource.Resource {
			return withMeta(&securityGroupResource{}, m)
		},
			object: map[string]any{"rules": map[string]any{"ingress": []any{}, "egress": []any{}}}, tags: "tags",
			durable: true, suffix: securityGroupResourceSuffix},
		{name: "subnet", make: func(m *Meta) resource.Resource { return withMeta(&subnetResource{}, m) },
			options: map[string]tftypes.Value{
				"network": str("n1"), "address_pool": str("/v1/regions/test/networking/address-pools/tenant"),
				"prefix_length": tftypes.NewValue(tftypes.Number, 24),
			},
			object: map[string]any{"prefixLength": 24, "addressPool": "/v1/regions/test/networking/address-pools/tenant"},
			tags:   "tags", randomProof: true, durable: true, suffix: subnetResourceSuffix},
		{name: "VPC peering", make: func(m *Meta) resource.Resource { return withMeta(&vpcPeeringResource{}, m) },
			options: map[string]tftypes.Value{"vpc": str("near"), "remote_vpc": str("far")},
			object:  map[string]any{"localVpc": "near", "remoteVpc": "far"}, tags: "tags", randomProof: true,
			durable: true, suffix: vpcPeeringResourceSuffix},
		{name: "file store", make: func(m *Meta) resource.Resource { return withMeta(&fileStoreResource{}, m) },
			options:     map[string]tftypes.Value{"share_type": str("nfs"), "capacity_gib": tftypes.NewValue(tftypes.Number, 100)},
			object:      map[string]any{"shareType": "nfs", "capacityGiB": 100, "etag": "e1", "reconciling": false},
			randomProof: true, durable: true, suffix: fileStoreResourceSuffix},
		{name: "instance group", make: func(m *Meta) resource.Resource {
			return withMeta(&instanceGroupResource{}, m)
		},
			options: map[string]tftypes.Value{"cluster_type": str("/v1/regions/test/compute/cluster-types/test"), nameNodePool: pools},
			object: map[string]any{"clusterType": "/v1/regions/test/compute/cluster-types/test",
				"nodePools": []any{map[string]any{"nodePool": "workers", "desiredCount": 1}}}},
	}
}

// receiptPlatform answers every create with receipt and every read with
// what readback returns for the id read and the tags the last create sent.
type receiptPlatform struct {
	t        *testing.T
	receipt  func(id string) (status int, body string)
	readback func(read int, id string, sent map[string]any) (status int, body map[string]any)

	mu           sync.Mutex
	posts, reads int
	sent         map[string]any
}

func (p *receiptPlatform) ServeHTTP(w http.ResponseWriter, req *http.Request) {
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
		p.reads++
		// A create token's read before the create finds nothing, so what
		// reads back afterwards arrived between that read and the create.
		status, object := http.StatusNotFound, map[string]any(nil)
		if p.posts > 0 {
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
func (k receiptKind) activeAs(id, uid string, tags map[string]any) map[string]any {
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

type receiptResult struct {
	// stored is any row in state, adopted a row that took what the read found.
	stored, adopted bool
	// reserved is a derived id the run still holds after the create.
	reserved     bool
	errors       string
	posts, reads int
}

// create runs Create with id and, when token isn't empty, that `create_token`.
func (k receiptKind) create(t *testing.T, id tftypes.Value, token string, p *receiptPlatform) receiptResult {
	t.Helper()
	p.t = t
	server := httptest.NewServer(p)
	defer server.Close()
	meta := testClusterMeta(t, server.URL, time.Minute)
	values := map[string]tftypes.Value{"id": id, "region": str("test"), "project": str("elsewhere")}
	if token != "" {
		// The run reserves the id a create token derives, as the CLI does.
		meta.derivedIDs = &derivedCreateIDs{}
		values[createTokenAttribute] = str(token)
	}
	r := k.make(meta)
	for name, value := range k.options {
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
	p.mu.Lock()
	defer p.mu.Unlock()
	errs := ""
	for _, d := range resp.Diagnostics.Errors() {
		errs += d.Summary() + ": " + d.Detail() + "\n"
	}
	got := receiptResult{stored: !resp.State.Raw.IsNull(), errors: errs, posts: p.posts, reads: p.reads}
	if token != "" {
		var ds diag.Diagnostics
		_, free := reserveCreatingDerivedID(meta, k.suffix, sdk.DeriveCreateID("elsewhere", "test", k.suffix, token), &ds)
		got.reserved = !free
	}
	if got.stored {
		var state types.String
		resp.Diagnostics.Append(resp.State.GetAttribute(t.Context(), path.Root(nameState), &state)...)
		got.adopted = state.ValueString() == "active"
	}
	return got
}

// receiptShapes are 2xx create answers that don't name both the object's ID
// and UID. "uid only" names the planted object's UID, which without the ID is
// no receipt either.
var receiptShapes = []struct {
	name   string
	answer func(id string) string
}{
	{"id only", func(id string) string { return `{"id":"` + id + `"}` }},
	{"uid only", func(string) string { return `{"uid":"` + plantedUID + `"}` }},
	{"empty object", func(string) string { return `{}` }},
	{"text/plain", func(string) string { return "created" }},
}

// An answer that names no UID proves nothing about what a read finds under
// the id, so an object someone else made there is never taken over.
func TestCreateReceiptWithoutUIDDoesNotAdoptAPlantedObject(t *testing.T) {
	t.Parallel()
	for _, kind := range receiptKinds(t) {
		for _, shape := range receiptShapes {
			for _, id := range receiptIDs {
				if nothingPlantableUnder(kind, id.id, id.token) {
					continue
				}
				for _, plant := range plantedOwners {
					t.Run(strings.Join([]string{kind.name, shape.name, id.name, plant.name}, "/"), func(t *testing.T) {
						checkPlantedReceiptRefused(t, kind, shape.answer, id.id, id.token, plant.tags)
					})
				}
			}
		}
	}
}

// plantedOwners are objects someone else made under the id: one with no
// token, one with another apply's.
var plantedOwners = []struct {
	name string
	tags map[string]any
}{
	{"no token", map[string]any{"owner": "someone-else"}},
	{"another token", map[string]any{"owner": "someone-else", createTokenTag(): "0123456789abcdef0123456789abcdef"}},
}

// A random id the provider generated is the proof of a kind that sends no
// token, so nothing can be planted under it.
func nothingPlantableUnder(kind receiptKind, id tftypes.Value, token string) bool {
	return id.IsNull() && token == "" && (kind.tags == "" || kind.randomProof) || token != "" && !kind.durable
}

func checkPlantedReceiptRefused(t *testing.T, kind receiptKind, answer func(id string) string, id tftypes.Value, token string, tags map[string]any) {
	t.Parallel()
	got := kind.create(t, id, token, &receiptPlatform{
		receipt: func(id string) (int, string) { return http.StatusCreated, answer(id) },
		readback: func(_ int, id string, _ map[string]any) (int, map[string]any) {
			return http.StatusOK, kind.activeAs(id, plantedUID, tags)
		},
	})
	// What the run reserved for the create is released, since the
	// create made nothing this state can show it holds.
	if got.stored || got.reserved || got.errors == "" || got.posts != 1 {
		t.Fatalf("stored=%t, reserved=%t after %d creates and %d reads, errors:\n%s",
			got.stored, got.reserved, got.posts, got.reads, got.errors)
	}
}

// The cluster create goes through the same success path with its own reads.
func TestClusterCreateReceiptWithoutUIDDoesNotAdoptAPlantedObject(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"planned", ""} {
		for _, shape := range receiptShapes {
			t.Run(shape.name+"/"+map[bool]string{true: "generated id", false: "configured id"}[id == ""], func(t *testing.T) {
				checkClusterPlantedReceiptRefused(t, id, shape.answer)
			})
		}
	}
}

func checkClusterPlantedReceiptRefused(t *testing.T, id string, receipt func(id string) string) {
	t.Parallel()
	api := newClusterAPI(t)
	api.answer = func(_ int, id string, w http.ResponseWriter) bool {
		answer := receipt(id)
		if !strings.HasPrefix(answer, "{") {
			w.Header().Set("Content-Type", "text/plain")
		}
		// What reads back under the id carries no token from this create.
		api.tags[id] = map[string]string{"owner": "someone-else"}
		w.WriteHeader(http.StatusCreated)
		if _, err := w.Write([]byte(answer)); err != nil {
			t.Errorf("write: %v", err)
		}
		return true
	}
	resp := createCluster(t, api.serve(), id)
	api.mu.Lock()
	defer api.mu.Unlock()
	if stored := !resp.State.Raw.IsNull(); stored || !resp.Diagnostics.HasError() || len(api.sent) != 1 {
		t.Fatalf("stored=%t after creates %v: %v", stored, api.sent, resp.Diagnostics)
	}
}

// A create answer with a UID is only as good as a read that confirms it.
func TestCreateReadbackWithoutUIDIsNotAdopted(t *testing.T) {
	t.Parallel()
	for _, kind := range receiptKinds(t) {
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			got := kind.create(t, str("planned"), "", &receiptPlatform{
				receipt: func(id string) (int, string) {
					return http.StatusCreated, `{"id":"` + id + `","uid":"` + ownUID + `"}`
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
// proves it: a generated id, or a create token the object carries. After a
// first read answers 404, the fixed ID lets the resend claim or create it in
// the same apply.
func TestCreateReceiptWithoutUIDRecoversItsOwnObject(t *testing.T) {
	t.Parallel()
	for _, kind := range receiptKinds(t) {
		for _, firstMissing := range []bool{false, true} {
			name := kind.name
			if firstMissing {
				name += "/first read 404"
			}
			t.Run(name, func(t *testing.T) { checkOwnObjectRecovered(t, kind, firstMissing) })
		}
	}
}

func checkOwnObjectRecovered(t *testing.T, kind receiptKind, firstMissing bool) {
	t.Parallel()
	got := kind.create(t, tftypes.NewValue(tftypes.String, nil), "", &receiptPlatform{
		receipt: func(id string) (int, string) { return http.StatusCreated, `{"id":"` + id + `"}` },
		readback: func(read int, id string, sent map[string]any) (int, map[string]any) {
			// Both the recovery lookup and the fresh resend check must see absence.
			if firstMissing && read <= 2 {
				return http.StatusNotFound, nil
			}
			return http.StatusOK, kind.activeAs(id, ownUID, sent)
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

// receiptIDs are the ways a create names its object: an id set in
// configuration, one it generates, or one a `create_token` derives.
var receiptIDs = []struct {
	name, token string
	id          tftypes.Value
}{
	{"configured id", "", str("planned")},
	{"generated id", "", tftypes.NewValue(tftypes.String, nil)},
	{"create_token", "durable-token", tftypes.NewValue(tftypes.String, nil)},
}

// A lost answer's read that proves the object is this create's still has to
// name its UID, whatever proved it: nothing is recorded, not even a row the
// wait refuses later, and a derived id's reservation is released.
func TestALostAnswerReadbackWithoutUIDRecordsNothing(t *testing.T) {
	t.Parallel()
	for _, kind := range receiptKinds(t) {
		for _, id := range receiptIDs {
			// Only a kind that sends its own token can prove a configured id.
			if id.token == "" && !id.id.IsNull() && (kind.tags == "" || kind.randomProof) || id.token != "" && !kind.durable {
				continue
			}
			// An ID-only 201 reads back through recoverUnidentifiedReceipt, a
			// 502 through the gateway's lookup and claim.
			for answer, receipt := range map[string]func(id string) (int, string){
				"id-only 201": func(id string) (int, string) { return http.StatusCreated, `{"id":"` + id + `"}` },
				"502": func(string) (int, string) {
					return http.StatusBadGateway, `{"error":{"code":502,"message":"bad gateway","details":[]}}`
				},
			} {
				t.Run(kind.name+"/"+id.name+"/"+answer, func(t *testing.T) {
					checkUIDLessReadbackRecordsNothing(t, kind, id.id, id.token, receipt)
				})
			}
		}
	}
}

func checkUIDLessReadbackRecordsNothing(t *testing.T, kind receiptKind, id tftypes.Value, token string, receipt func(id string) (int, string)) {
	t.Parallel()
	got := kind.create(t, id, token, &receiptPlatform{
		receipt: receipt,
		readback: func(_ int, id string, sent map[string]any) (int, map[string]any) {
			return http.StatusOK, kind.activeAs(id, "", sent)
		},
	})
	if got.stored || got.reserved || got.errors == "" || got.posts != 1 {
		t.Fatalf("stored=%t reserved=%t after %d creates and %d reads, errors:\n%s",
			got.stored, got.reserved, got.posts, got.reads, got.errors)
	}
}

// A security group with a `create_token` goes through the SDK's create-or-adopt.
// The SDK won't adopt what carries the token without a UID (CreateKey.Owns), so
// sdkRefusal must report it as a read without a UID, not take it, and release
// the derived id. sdkAttempt's own check behind it is unreachable while Owns holds.
func TestAnSDKAdoptionWithoutUIDIsRefused(t *testing.T) {
	t.Parallel()
	kind := receiptKinds(t)[1]
	got := kind.create(t, tftypes.NewValue(tftypes.String, nil), "durable-token", &receiptPlatform{
		receipt: func(string) (int, string) {
			return http.StatusConflict, `{"error":{"code":409,"message":"already exists","details":[]}}`
		},
		readback: func(_ int, id string, sent map[string]any) (int, map[string]any) {
			return http.StatusOK, kind.activeAs(id, "", sent)
		},
	})
	if got.stored || got.reserved || !strings.Contains(got.errors, "returned no UID") || got.posts != 1 {
		t.Fatalf("stored=%t reserved=%t after %d creates and %d reads, errors:\n%s",
			got.stored, got.reserved, got.posts, got.reads, got.errors)
	}
}

func namedTimeoutReceipt(key string) func(id string) (int, string) {
	return func(id string) (int, string) {
		return http.StatusGatewayTimeout,
			`{"error":{"code":504,"message":"timed out","details":[{"metadata":{"` + key + `":"` + id + `"}}]}}`
	}
}

// A 504 naming the ID names no UID, so it binds only an object a read proves
// is this create's: the token it sent, the ID it generated, or the ID its
// `create_token` derives where that kind recovers without import. The read may
// answer 404 until the slow workflow makes the object, so a read after the
// wait counts too.
func TestA504NamingTheIDBindsOnlyAProvenObject(t *testing.T) {
	t.Parallel()
	keys := map[string]string{"security group": "securityGroupId", "file store": "fileStoreId", "instance group": "instanceGroupId"}
	for _, kind := range receiptKinds(t) {
		if key := keys[kind.name]; key != "" {
			run504Cases(t, kind, key)
		}
	}
}

type timeoutReadback struct {
	name string
	own  bool
	read func(k receiptKind, read int, id string, sent map[string]any) (int, map[string]any)
}

var timeoutPlantedTags = map[string]any{"owner": "someone-else"}

var timeoutReadbacks = []timeoutReadback{
	{"own", true, func(k receiptKind, _ int, id string, sent map[string]any) (int, map[string]any) {
		return http.StatusOK, k.activeAs(id, ownUID, sent)
	}},
	{"own after a 404", true, func(k receiptKind, read int, id string, sent map[string]any) (int, map[string]any) {
		if read == 1 {
			return http.StatusNotFound, nil
		}
		return http.StatusOK, k.activeAs(id, ownUID, sent)
	}},
	{"planted", false, func(k receiptKind, _ int, id string, _ map[string]any) (int, map[string]any) {
		return http.StatusOK, k.activeAs(id, plantedUID, timeoutPlantedTags)
	}},
	{"planted after a 404", false, func(k receiptKind, read int, id string, _ map[string]any) (int, map[string]any) {
		if read == 1 {
			return http.StatusNotFound, nil
		}
		return http.StatusOK, k.activeAs(id, plantedUID, timeoutPlantedTags)
	}},
	{"another id", false, func(k receiptKind, _ int, _ string, _ map[string]any) (int, map[string]any) {
		return http.StatusOK, k.activeAs("someone-elses", plantedUID, timeoutPlantedTags)
	}},
}

func run504Cases(t *testing.T, kind receiptKind, key string) {
	for _, id := range receiptIDs {
		if id.token != "" && !kind.durable {
			continue
		}
		generated := id.id.IsNull() && id.token == ""
		// Only the security group sends its own token, and recovers a
		// `create_token` without import; any kind proves a generated id.
		provable := generated || kind.name == "security group"
		for _, read := range timeoutReadbacks {
			// An object under a generated id is this create's whatever it carries.
			if generated && kind.name != "security group" && strings.HasPrefix(read.name, "planted") {
				continue
			}
			t.Run(strings.Join([]string{kind.name, id.name, read.name}, "/"), func(t *testing.T) {
				check504Binding(t, kind, key, id.id, id.token, read, provable, generated)
			})
		}
	}
}

func check504Binding(t *testing.T, kind receiptKind, key string, id tftypes.Value, token string, read timeoutReadback, provable, generated bool) {
	t.Parallel()
	var mu sync.Mutex
	afterCreate := 0
	got := kind.create(t, id, token, &receiptPlatform{
		receipt: namedTimeoutReceipt(key),
		readback: func(_ int, id string, sent map[string]any) (int, map[string]any) {
			mu.Lock()
			afterCreate++
			n := afterCreate
			mu.Unlock()
			return read.read(kind, n, id, sent)
		},
	})
	if read.own && provable {
		if !got.adopted || got.errors != "" || got.posts != 1 {
			t.Fatalf("own object not recovered: adopted=%t after %d creates and %d reads, errors:\n%s",
				got.adopted, got.posts, got.reads, got.errors)
		}
		return
	}
	// A read that answers for another id is a failed read to a kind whose
	// reader checks identity, not an ownership refusal: a generated id may
	// stay in state, unbound, for the next apply to read back, and a
	// derived id keeps its reservation as any unresolved create does.
	another := read.name == "another id"
	stored := got.stored && (!generated || !another)
	if stored || got.adopted || got.reserved && !another || got.errors == "" || got.posts != 1 {
		t.Fatalf("stored=%t adopted=%t reserved=%t after %d creates and %d reads, errors:\n%s",
			got.stored, got.adopted, got.reserved, got.posts, got.reads, got.errors)
	}
}

func setReceiptLink(req *http.Request, id string, object map[string]any) {
	if returned, ok := object["id"].(string); ok {
		object["selfLink"] = strings.TrimSuffix(req.URL.Path, id) + returned
	}
}

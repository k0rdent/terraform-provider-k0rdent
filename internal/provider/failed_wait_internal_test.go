package provider

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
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

// The requirement is that a wait which expires or is interrupted leaves the resource
// recorded, so the next run resumes it, and that nothing is deleted because a
// wait failed. Both are asked of every kind, so both are checked per kind
// here rather than once through createFinish, which a kind could stop using.

// pendingKind is one resource kind that waits after it writes: how to build it,
// a plan for its create, the body every read answers while it is still
// settling, and the attribute that identifies it in state.
type pendingKind struct {
	build  func(*Meta) resource.Resource
	plan   func(t *testing.T, r resource.Resource) map[string]tftypes.Value
	body   map[string]any
	idAttr string
}

func pendingKinds() map[string]pendingKind {
	scoped := func(extra map[string]tftypes.Value) func(*testing.T, resource.Resource) map[string]tftypes.Value {
		return func(*testing.T, resource.Resource) map[string]tftypes.Value {
			v := map[string]tftypes.Value{"region": str("test"), "project": str("elsewhere")}
			for k, x := range extra {
				v[k] = x
			}
			return v
		}
	}
	pool := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"size": tftypes.Number}}
	return map[string]pendingKind{
		"cluster": {
			build: func(m *Meta) resource.Resource { return withMeta(&clusterResource{}, m) },
			plan:  scoped(map[string]tftypes.Value{"id": str("c1"), "cluster_type": str("/v1/regions/test/compute/cluster-types/test")}),
			body: map[string]any{
				"id": "c1", "clusterType": "/v1/regions/test/compute/cluster-types/test",
				"nodePools": []any{}, "nodeCount": 0, "state": "creating", "securityGroups": []any{},
				"selfLink":  "/v1/regions/test/projects/elsewhere/compute/clusters/c1",
				"uid":       "00000000-0000-4000-8000-00000000000a",
				"createdAt": "2026-09-22T00:00:00Z", "updatedAt": "2026-09-22T00:00:00Z",
				"health": map[string]string{"state": "unknown"},
			},
			idAttr: "id",
		},
		"instance group": {
			build: func(m *Meta) resource.Resource {
				return withMeta(&instanceGroupResource{}, m)
			},
			plan: scoped(map[string]tftypes.Value{
				"id":           str("g1"),
				"cluster_type": str("/v1/regions/test/compute/cluster-types/test"),
				"node_pool": tftypes.NewValue(tftypes.Map{ElementType: pool}, map[string]tftypes.Value{
					"workers": tftypes.NewValue(pool, map[string]tftypes.Value{"size": tftypes.NewValue(tftypes.Number, 1)}),
				}),
			}),
			body: map[string]any{
				"id": "g1", "clusterType": "/v1/regions/test/compute/cluster-types/test",
				"nodePools": []any{}, "state": "creating",
				"selfLink": "/v1/regions/test/projects/elsewhere/compute/instance-groups/g1",
			},
			idAttr: "id",
		},
		"file store": {
			build:  func(m *Meta) resource.Resource { return withMeta(&fileStoreResource{}, m) },
			plan:   func(*testing.T, resource.Resource) map[string]tftypes.Value { return fileStorePlan(nil) },
			body:   fileStoreBody("creating"),
			idAttr: "id",
		},
		"network": {
			build: func(m *Meta) resource.Resource { return withMeta(&networkResource{}, m) },
			plan: func(t *testing.T, r resource.Resource) map[string]tftypes.Value {
				return scoped(map[string]tftypes.Value{
					"id":   str("n1"),
					"evpn": nestedValue(t, r, "evpn", map[string]tftypes.Value{"service_type": str("l3vpn")}),
				})(t, r)
			},
			body:   map[string]any{"id": "n1", "type": "evpn", "state": "creating", "evpn": map[string]any{"type": "l3vpn"}},
			idAttr: "id",
		},
		"subnet": {
			build: func(m *Meta) resource.Resource { return withMeta(&subnetResource{}, m) },
			plan: scoped(map[string]tftypes.Value{
				"id": str("s1"), "network": str("n1"),
				"address_pool":  str("/v1/regions/test/networking/address-pools/tenant"),
				"prefix_length": tftypes.NewValue(tftypes.Number, 24),
			}),
			body: map[string]any{
				"id": "s1", "state": "creating", "prefixLength": 24,
				"addressPool": "/v1/regions/test/networking/address-pools/tenant",
			},
			idAttr: "id",
		},
		"security group": {
			build: func(m *Meta) resource.Resource {
				return withMeta(&securityGroupResource{}, m)
			},
			plan: func(t *testing.T, r resource.Resource) map[string]tftypes.Value {
				return scoped(map[string]tftypes.Value{"id": str("g1"), "ingress": ruleList(t, r, "ingress", 1)})(t, r)
			},
			body: map[string]any{"id": "g1", "state": "creating", "rules": map[string]any{
				"ingress": []any{map[string]any{"action": "permit", "protocol": "tcp", "sourcePrefix": "10.0.0.0/8",
					"destinationPrefix": "0.0.0.0/0", "destinationPortRange": "22"}}, "egress": []any{}}},
			idAttr: "id",
		},
		"VPC peering": {
			build: func(m *Meta) resource.Resource { return withMeta(&vpcPeeringResource{}, m) },
			plan: scoped(map[string]tftypes.Value{
				"id": str("p1"), "vpc": str("near"),
				"remote_vpc": str("/v1/regions/test/projects/other/networking/vpcs/far"),
			}),
			body:   peeringBody("creating"),
			idAttr: "id",
		},
		// The binding has no id of its own: the VPC it binds is what state
		// has to carry for the next run to find it.
		"VPC security group binding": {
			build: func(m *Meta) resource.Resource {
				return withMeta(&vpcSecurityGroupsResource{}, m)
			},
			plan: func(*testing.T, resource.Resource) map[string]tftypes.Value {
				return map[string]tftypes.Value{
					"vpc": str("v1"), "region": str("test"), "project": str("elsewhere"),
					"security_groups": tftypes.NewValue(tftypes.List{ElementType: tftypes.String},
						[]tftypes.Value{str("g1")}),
				}
			},
			body:   map[string]any{"id": "v1", "state": "updating", "securityGroups": []any{"g1"}, "uid": "00000000-0000-4000-8000-0000000000aa"},
			idAttr: "vpc",
		},
	}
}

// pendingPlatform accepts every write and never lets anything settle. It
// records every request, and interrupt, when set, is called on the first read,
// the way Terraform cancels the context of an apply interrupted mid-wait.
// pendingUID is the UID a pendingPlatform's create makes when a test doesn't set one.
const pendingUID = "00000000-0000-4000-8000-00000000000f"

type pendingPlatform struct {
	mu       sync.Mutex
	requests []string
	body     map[string]any
	// interrupt runs on the first read of what the create made.
	interrupt func()
	posted    bool
	// createdUID, when set, is the uid the create's answer names, and a read
	// without readUID names it too when body has none. Unset, it's body's
	// uid, or pendingUID.
	createdUID string
	// readUID, when set, makes the create answer 504 naming the id it was
	// sent, and every read after it name readUID and carry the tags the
	// create sent, its token among them.
	readUID string
	sentID  string
	tags    any
}

func (p *pendingPlatform) serve(t *testing.T) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.requests = append(p.requests, r.Method+" "+r.URL.Path)
		bindingPath := strings.Contains(r.URL.Path, "/networking/vpcs/") && !strings.Contains(r.URL.Path, "/peerings")
		if r.Method == http.MethodGet && !p.posted {
			vpc := maps.Clone(p.body)
			p.mu.Unlock()
			if !bindingPath {
				writeTestError(t, w, http.StatusNotFound, "not created yet")
				return
			}
			vpc["state"] = "active" // The VPC is there before anything binds to it.
			writeJSON(w, vpc)
			return
		}
		p.posted = p.posted || r.Method == http.MethodPost
		interrupt := p.interrupt
		if r.Method == http.MethodGet {
			p.interrupt = nil
		}
		p.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPost:
			if p.readUID != "" {
				var sent struct {
					ID   string `json:"id"`
					Tags any    `json:"tags"`
				}
				if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
					t.Errorf("read create: %v", err)
				}
				p.mu.Lock()
				p.sentID, p.tags = sent.ID, sent.Tags
				p.mu.Unlock()
				// Each kind's 504 names it under its own key. A kind with no
				// key of its own reads it back as any 504.
				w.WriteHeader(http.StatusGatewayTimeout)
				if err := json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
					"code": 504, "message": "deadline exceeded", "details": []any{map[string]any{"metadata": map[string]any{
						"clusterId": sent.ID, "instanceGroupId": sent.ID, "fileStoreId": sent.ID, "securityGroupId": sent.ID,
					}}},
				}}); err != nil {
					t.Errorf("write: %v", err)
				}
				return
			}
			p.mu.Lock()
			p.tags = postedTags(t, r)
			p.mu.Unlock()
			// The binding's POST answers 202, every create 201.
			status := http.StatusCreated
			if strings.Contains(r.URL.Path, "/networking/vpcs/") && !strings.Contains(r.URL.Path, "/peerings") {
				status = http.StatusAccepted
			}
			w.WriteHeader(status)
		case http.MethodGet:
			if interrupt != nil {
				interrupt()
			}
		}
		body := p.body
		p.mu.Lock()
		extra := map[string]any{"tags": p.tags}
		p.mu.Unlock()
		// The platform names a create's UID in its answer and its reads. The
		// binding creates nothing, so it has none.
		created := cmp.Or(p.createdUID, pendingUID)
		if own, ok := p.body["uid"].(string); ok && p.createdUID == "" {
			created = own
		}
		binding := strings.Contains(r.URL.Path, "/networking/vpcs/") && !strings.Contains(r.URL.Path, "/peerings")
		switch {
		case binding:
		case r.Method == http.MethodPost:
			extra["uid"] = created
		case r.Method == http.MethodGet && p.readUID != "":
			p.mu.Lock()
			extra["uid"], extra["tags"] = p.readUID, p.tags
			if p.sentID != "" {
				extra["id"] = p.sentID
				// What the 504 named reads back under the id the create sent, a generated one included.
				if self, ok := p.body["selfLink"].(string); ok {
					extra["selfLink"] = self[:strings.LastIndex(self, "/")+1] + p.sentID
				}
			}
			p.mu.Unlock()
		case r.Method == http.MethodGet && p.body["uid"] == nil:
			extra["uid"] = created
		}
		if len(extra) > 0 {
			for k, v := range p.body {
				if _, updated := extra[k]; !updated {
					extra[k] = v
				}
			}
			body = extra
		}
		if r.Method == http.MethodGet && p.readUID != "" && !binding {
			// What the 504 named reads back under the id the create sent, a generated one included.
			id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			body["id"] = id
			if self, ok := body["selfLink"].(string); ok {
				body["selfLink"] = self[:strings.LastIndex(self, "/")+1] + id
			}
		}
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func (p *pendingPlatform) destructive() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, req := range p.requests {
		if strings.HasPrefix(req, http.MethodDelete+" ") || strings.HasSuffix(req, "/cancel") {
			out = append(out, req)
		}
	}
	return out
}

func TestAFailedWaitKeepsEveryKindInState(t *testing.T) {
	for kind, k := range pendingKinds() {
		for mode, interrupted := range map[string]bool{"times out": false, "is interrupted": true} {
			t.Run(kind+" whose wait "+mode, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				platform := &pendingPlatform{body: k.body}
				timeout := 300 * time.Millisecond
				if interrupted {
					platform.interrupt, timeout = cancel, time.Minute
				}
				r := k.build(testClusterMeta(t, platform.serve(t).URL, timeout))
				planRaw, s := testValue(t, r, k.plan(t, r))
				resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(planRaw.Type(), nil), Schema: s.Schema}}
				freshPrivate(t, &resp.Private, nil)
				r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}}, &resp)

				if interrupted && kind != "VPC security group binding" {
					checkInterruptedCreateKept(t, resp)
				} else {
					checkStoppedCreateFailed(t, resp)
				}
				if resp.State.Raw.IsNull() {
					t.Fatalf("nothing was written to state, so the next run cannot find what was created: %v",
						resp.Diagnostics.Errors())
				}
				var id types.String
				resp.Diagnostics.Append(resp.State.GetAttribute(context.Background(), path.Root(k.idAttr), &id)...)
				if id.ValueString() == "" {
					t.Errorf("state carries no %s, so the next run cannot resume", k.idAttr)
				}
				if sent := platform.destructive(); len(sent) > 0 {
					t.Errorf("a failed wait sent %v", sent)
				}
			})
		}
	}
}

// An error, so no pipeline reads the object as ready, saying it's still
// being built and how to wait for it. The binding creates nothing, so it
// says it didn't settle.
func checkStoppedCreateFailed(t *testing.T, resp resource.CreateResponse) {
	t.Helper()
	if !resp.Diagnostics.HasError() {
		t.Fatal("a create whose wait never ended reported success")
	}
	e := resp.Diagnostics.Errors()[0]
	switch {
	case strings.Contains(e.Summary(), "did not settle"):
	case !strings.Contains(e.Summary(), "is still being created"):
		t.Fatalf("the create failed before its wait: %s", e.Summary())
	case !strings.Contains(e.Detail(), "terraform untaint '<address>'\n    terraform apply"):
		t.Errorf("the error doesn't give the untaint and apply:\n%s", e.Detail())
	}
}

// An interrupted create with a verified UID returns a warning, not an error,
// so Terraform keeps the row untainted, and marks the create unsettled so the
// next plan waits for the same object.
func checkInterruptedCreateKept(t *testing.T, resp resource.CreateResponse) {
	t.Helper()
	if resp.Diagnostics.HasError() {
		t.Fatalf("an interrupted create returned an error, so Terraform taints it: %v", resp.Diagnostics.Errors())
	}
	warnings := resp.Diagnostics.Warnings()
	if len(warnings) == 0 || !strings.Contains(warnings[0].Summary(), "is still being created") ||
		!strings.Contains(warnings[0].Detail(), "The run was interrupted while the") ||
		!strings.Contains(warnings[0].Detail(), "State records it untainted") {
		t.Errorf("the interrupted create doesn't warn that it's kept: %v", warnings)
	}
	if !createUnsettled(context.Background(), resp.Private) {
		t.Error("the interrupted create isn't marked unsettled, so the next plan won't wait for it")
	}
}

type createUIDCase struct {
	name, created, read, held string
	// wantError is a substring of the error the create reports, empty for none.
	wantError string
}

func TestCreateKeepsTheUIDFromItsAnswer(t *testing.T) {
	const answered = "00000000-0000-4000-8000-0000000000aa"
	const other = "00000000-0000-4000-8000-0000000000bb"
	kinds := pendingKinds()
	for _, kind := range []string{"instance group", "file store", "network", "subnet", "security group", "VPC peering"} {
		k := kinds[kind]
		for _, tc := range []createUIDCase{
			{name: "matching readback", created: answered, read: answered, held: answered},
			{name: "different readback", created: answered, read: other, held: answered, wantError: "another object under that ID"},
			// The answer proves which object the create made, and a read that names
			// no UID can't show it's that one.
			{name: "readback without a UID", created: answered, held: answered, wantError: "Could not confirm the new"},
			// An answer without a UID proves nothing, and a configured id with
			// no token to match leaves nothing else to prove it.
			{name: "answer without a UID", read: answered, wantError: "already exists"},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) { checkCreateUID(t, k, tc) })
		}
	}
}

func checkCreateUID(t *testing.T, k pendingKind, tc createUIDCase) {
	t.Helper()
	ctx := t.Context()
	meta := testClusterMeta(t, "http://localhost", time.Minute)
	meta.Client = testHandlerClient(t, absentUntilCreated(t, createUIDFixture(t, k.body, tc)))
	r := k.build(meta)
	raw, schema := testValue(t, r, k.plan(t, r))
	resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(raw.Type(), nil), Schema: schema.Schema}}
	freshPrivate(t, &resp.Private, nil)
	r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Raw: raw, Schema: schema.Schema}}, &resp)
	wantError := tc.wantError != ""
	if resp.Diagnostics.HasError() != wantError || (wantError && !strings.Contains(diagText(resp.Diagnostics), tc.wantError)) {
		t.Errorf("create diagnostics = %s, want an error saying %q", diagText(resp.Diagnostics), tc.wantError)
	}
	if got := heldUID(ctx, resp.Private); got != tc.held {
		t.Errorf("recorded UID = %q, want %q", got, tc.held)
	}
	var state types.String
	if diags := resp.State.GetAttribute(ctx, path.Root("state"), &state); diags.HasError() {
		t.Fatal(diagText(diags))
	}
	if active := state.ValueString() == "active"; active == wantError {
		t.Errorf("state = %s, want active: %t", state, !wantError)
	}
}

func createUIDFixture(t *testing.T, fixture map[string]any, tc createUIDCase) http.Handler {
	t.Helper()
	var tags map[string]any
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body := make(map[string]any, len(fixture)+1)
		for key, value := range fixture {
			if key != "uid" {
				body[key] = value
			}
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case http.MethodPost:
			if tc.created != "" {
				tags = postedTags(t, req)
				body["uid"] = tc.created
			}
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			body["state"] = "active"
			if tc.read != "" {
				body["uid"] = tc.read
			}
		default:
			t.Errorf("unexpected %s during create", req.Method)
		}
		body["tags"] = tags
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Errorf("write create fixture: %v", err)
		}
	})
}

// A create whose wait fails keeps the uid of what it made, so the row, tainted
// or kept, stays bound to it. Without it, the next refresh would take whatever it found
// under the id, a cluster another tool made there after this one was deleted
// included, and a destroy would delete that. The uid comes from the 201, or
// from the kind's own read back after a 504, since that answer names none. A
// wait that's interrupted stops on its first read, which would be the read
// back, so a 504 is only waited out to its timeout.
func TestAFailedWaitRecordsTheUIDOfWhatTheCreateMade(t *testing.T) {
	const made = "00000000-0000-4000-8000-0000000000aa"
	for kind, k := range pendingKinds() {
		if kind == "VPC security group binding" {
			continue // it creates nothing, so it has no uid to record
		}
		for _, tc := range []struct {
			name              string
			read, interrupted bool
		}{
			{"201, wait times out", false, false},
			{"201, wait interrupted", false, true},
			{"504, read back, wait times out", true, false},
		} {
			t.Run(kind+" answered "+tc.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				body := map[string]any{}
				for name, v := range k.body {
					if name != "uid" {
						body[name] = v
					}
				}
				platform := &pendingPlatform{body: body, createdUID: made}
				if tc.read {
					platform = &pendingPlatform{body: body, readUID: made}
				}
				timeout := 300 * time.Millisecond
				if tc.interrupted {
					platform.interrupt, timeout = cancel, time.Minute
				}
				r := k.build(testClusterMeta(t, platform.serve(t).URL, timeout))
				values := k.plan(t, r)
				// The 504 response lacks a UID, and file stores have no token
				// tag. Only the derived ID links the store to the request. The
				// next apply can use the same ID, so this run saves no row.
				if tc.read && kind == "file store" {
					values["id"], values[createTokenAttribute] = tftypes.NewValue(tftypes.String, nil), str("run-1")
				}
				planRaw, s := testValue(t, r, values)
				resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(planRaw.Type(), nil), Schema: s.Schema}}
				freshPrivate(t, &resp.Private, nil)
				r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}, Config: tfsdk.Config{Raw: planRaw, Schema: s.Schema}}, &resp)
				if tc.read && (kind == instanceGroupKind || kind == "file store") {
					// The group exposes no value that links it to the object
					// named in the 504 response.
					if !resp.Diagnostics.HasError() || !resp.State.Raw.IsNull() || heldUID(context.Background(), resp.Private) != "" {
						t.Errorf("the %s was recorded: %v", kind, resp.State.Raw)
					}
					if again := strings.Contains(diagText(resp.Diagnostics), "Apply again with the same create token"); again != (kind == "file store") {
						t.Errorf("offers the same token again = %t: %v", again, resp.Diagnostics)
					}
					return
				}
				if tc.interrupted {
					checkInterruptedCreateKept(t, resp)
				} else if !resp.Diagnostics.HasError() {
					t.Fatal("a create whose wait never ended reported success")
				}
				if resp.State.Raw.IsNull() {
					t.Fatalf("nothing was written to state: %v", resp.Diagnostics.Errors())
				}
				if got := heldUID(context.Background(), resp.Private); got != made {
					t.Errorf("recorded uid = %q, want %q: %v", got, made, resp.Diagnostics.Errors())
				}
			})
		}
	}
}

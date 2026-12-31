package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// Only CONFLICT_IMMUTABLE is the backend refusing. A change in flight is not.
func TestBindingConflictNamesTheBackendOnlyWhenItIsTheCause(t *testing.T) {
	for reason, wantBackendHint := range map[string]bool{"CONFLICT_IMMUTABLE": true, "CONFLICT_IN_USE": false} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				writeJSON(w, map[string]any{"id": "v1", "uid": identityHeld, "state": "active", "securityGroups": []any{}})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			if err := json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
				"code": 409, "message": "refused", "status": "CONFLICT",
				"details": []any{map[string]any{"reason": reason}},
			}}); err != nil {
				t.Errorf("write: %v", err)
			}
		}))
		diags := attachG1(t, withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, server.URL, time.Minute)), "v1")
		server.Close()
		gotHint := false
		for _, d := range diags.Warnings() {
			gotHint = gotHint || d.Summary() == "Check the VPC's fabric backend"
		}
		if gotHint != wantBackendHint {
			t.Errorf("%s: backend hint = %v, want %v", reason, gotHint, wantBackendHint)
		}
	}
}

func TestBindingUpdateReportsARefusedConfirm(t *testing.T) {
	const uid = "00000000-0000-4000-8000-0000000000aa"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/networking/vpcs/v1") {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		if _, err := w.Write([]byte(`{"error":{"code":404,"message":"VPC is gone","requestId":"confirm-404","status":"NOT_FOUND","details":[{"reason":"NOT_FOUND"}]}}`)); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	defer server.Close()

	r := withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, server.URL, time.Minute))
	planRaw, s := testValue(t, r, bindingValues("v1", "g1"))
	resp := resource.UpdateResponse{State: tfsdk.State{Raw: planRaw, Schema: s.Schema}}
	freshPrivate(t, &resp.Private, nil)
	if diags := recordUID(context.Background(), resp.Private, uid); diags.HasError() {
		t.Fatal(diags)
	}
	r.Update(context.Background(), resource.UpdateRequest{
		Plan:  tfsdk.Plan{Raw: planRaw, Schema: s.Schema},
		State: tfsdk.State{Raw: planRaw, Schema: s.Schema},
	}, &resp)

	got := diagText(resp.Diagnostics)
	if !strings.Contains(got, "404") || !strings.Contains(got, "VPC is gone") {
		t.Errorf("the refusal is missing from the diagnostic:\n%s", got)
	}
	if strings.Contains(got, "did not complete") {
		t.Errorf("the platform refusal was reported as a transport failure:\n%s", got)
	}
}

// Taking a binding off puts the VPC's platform-managed DEFAULT group back on,
// which filters differently from the groups it replaces. A replacement takes
// the old binding off just as a destroy does, and the old VPC keeps DEFAULT
// when the new binding names another one, so both plans carry the warning. A change made in place swaps
// one list for another and never passes through DEFAULT, so it doesn't.
func TestTheWideningWarningFiresOnEveryPlanThatTakesTheBindingOff(t *testing.T) {
	r := withMeta(&vpcSecurityGroupsResource{}, &Meta{Region: "test", Project: "test"})
	groups := func(ids ...string) tftypes.Value {
		vals := make([]tftypes.Value, len(ids))
		for i, id := range ids {
			vals[i] = str(id)
		}
		return tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, vals)
	}
	prior := map[string]tftypes.Value{
		"vpc": str("v1"), "region": str("test"), "project": str("test"), "security_groups": groups("sg-a"),
	}
	for _, tc := range []struct {
		name   string
		change map[string]tftypes.Value
		warns  bool
	}{
		{"another vpc", map[string]tftypes.Value{"vpc": str("v2")}, true},
		{"a vpc known only after apply", map[string]tftypes.Value{"vpc": tftypes.NewValue(tftypes.String, tftypes.UnknownValue)}, true},
		{"another project", map[string]tftypes.Value{"project": str("elsewhere")}, true},
		{"another region", map[string]tftypes.Value{"region": str("west")}, true},
		{"the groups in place", map[string]tftypes.Value{"security_groups": groups("sg-a", "sg-b")}, false},
		{"nothing", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkVPCBindingPlanWarning(t, r, prior, tc.change, tc.warns)
		})
	}

	t.Run("destroy", func(t *testing.T) {
		stateRaw, s := testValue(t, r, prior)
		resp := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Raw: tftypes.NewValue(stateRaw.Type(), nil), Schema: s.Schema}}
		r.ModifyPlan(context.Background(), resource.ModifyPlanRequest{
			Config: tfsdk.Config{Raw: tftypes.NewValue(stateRaw.Type(), nil), Schema: s.Schema},
			Plan:   tfsdk.Plan{Raw: tftypes.NewValue(stateRaw.Type(), nil), Schema: s.Schema},
			State:  tfsdk.State{Raw: stateRaw, Schema: s.Schema},
		}, &resp)
		if wideningWarning(resp.Diagnostics) == "" {
			t.Errorf("a destroy did not warn: %v", resp.Diagnostics)
		}
	})
}

func wideningWarning(diags diag.Diagnostics) string {
	for _, d := range diags.Warnings() {
		if strings.Contains(d.Summary(), "changes the VPC's filter") {
			return d.Summary() + " " + d.Detail()
		}
	}
	return ""
}

// What the warning and the description say has to hold under every way
// Terraform runs a replacement. With create_before_destroy on the same VPC the
// destroy runs last, finds the new binding and leaves it, so the VPC isn't on
// DEFAULT at all, and the texts mustn't say it ends the apply there. And a
// replacement forced by `-replace` or
// `replace_triggered_by` is decided by Terraform alone, so the provider's plan
// can't see it coming, and the description mustn't promise a warning there.
func TestTheWideningTextsHoldUnderEveryReplacement(t *testing.T) {
	r := withMeta(&vpcSecurityGroupsResource{}, &Meta{Region: "test", Project: "test"})
	prior := map[string]tftypes.Value{
		"vpc": str("v1"), "region": str("test"), "project": str("test"),
		"security_groups": tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, []tftypes.Value{str("sg-a")}),
	}
	resp := planOf(t, r, prior, with(prior, map[string]tftypes.Value{"project": str("elsewhere")}))
	got := wideningWarning(resp.Diagnostics)
	if !strings.Contains(got, "create_before_destroy") {
		t.Errorf("the replacement warning doesn't say what create_before_destroy does: %s", got)
	}
	if strings.Contains(got, "because the destroy then runs last") {
		t.Errorf("the replacement warning says create_before_destroy leaves the VPC on DEFAULT: %s", got)
	}

	var s resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &s)
	desc := s.Schema.MarkdownDescription
	if strings.Contains(desc, "the plan warns when either is coming") {
		t.Error("the description promises a warning the provider can't give for -replace or replace_triggered_by")
	}
	if strings.Contains(desc, "so the VPC is left on DEFAULT after the apply") {
		t.Error("the description says create_before_destroy leaves the VPC on DEFAULT")
	}
	for _, want := range []string{"create_before_destroy", "-replace", "replace_triggered_by"} {
		if !strings.Contains(desc, want) {
			t.Errorf("the description doesn't mention %s", want)
		}
	}
}

func TestBindingSchemaNamesVPCAsTransitionalObject(t *testing.T) {
	r := withMeta(&vpcSecurityGroupsResource{}, &Meta{Region: "test", Project: "test"})
	var s resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &s)
	page, err := os.ReadFile("../../docs/resources/vpc_security_groups.md")
	if err != nil {
		t.Fatal(err)
	}
	frontmatter, body, ok := strings.Cut(strings.TrimPrefix(string(page), "---\n"), "\n---\n")
	if !ok {
		t.Fatal("the binding page is missing its frontmatter")
	}
	for _, tc := range []struct {
		name, text, transition string
	}{
		{"schema", s.Schema.MarkdownDescription, "the VPC enters `updating`"},
		{"frontmatter", frontmatter, "the VPC enters updating"},
		{"body", body, "the VPC enters `updating`"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.transition + " during rendering and the owner remains in its current state"
			if !strings.Contains(tc.text, want) {
				t.Errorf("binding description doesn't state %q", want)
			}
			if strings.Contains(tc.text, "owner goes transitional") {
				t.Error("binding description names the owner as the transitional object")
			}
		})
	}
}

// A destroy clears the binding only when the VPC still holds exactly what this
// instance last read there. Order counts, because the fabric matches rules
// first-match and so two orders are two filters. And a binding that a newer
// instance wrote earlier in the same run belongs to that instance even when
// it names the same groups, which is what -replace with create_before_destroy
// writes.
func TestADestroyClearsOnlyTheBindingItLastRead(t *testing.T) {
	for _, tc := range []struct {
		name           string
		live, lastRead []string
		newer          []string
		want           bindingVerdict
	}{
		{"unchanged", []string{"a", "b"}, []string{"a", "b"}, nil, bindingOurs},
		{"reordered", []string{"b", "a"}, []string{"a", "b"}, nil, bindingChanged},
		{"a group added", []string{"a", "b"}, []string{"a"}, nil, bindingChanged},
		{"a group taken off", []string{"a"}, []string{"a", "b"}, nil, bindingChanged},
		{"set back to the default", []string{"default"}, []string{"a"}, nil, bindingChanged},
		{"the default this instance asked for", []string{"default"}, []string{"default"}, nil, bindingOurs},
		{"nothing recorded to compare", []string{"a"}, nil, nil, bindingOurs},
		{"a known empty binding changed", []string{"a"}, []string{}, nil, bindingChanged},
		{"a known empty binding is unchanged", []string{}, []string{}, nil, bindingOurs},
		{"a newer instance wrote other groups", []string{"b"}, []string{"a"}, []string{"b"}, bindingNewer},
		{"a newer instance wrote the same groups", []string{"a"}, []string{"a"}, []string{"a"}, bindingNewer},
		{"changed again after a newer instance wrote", []string{"c"}, []string{"a"}, []string{"b"}, bindingChanged},
		{"a newer instance's write in another order", []string{"b", "a"}, []string{"a", "b"}, []string{"a", "b"}, bindingChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := destroyVerdict(tc.live, tc.lastRead, tc.newer); got != tc.want {
				t.Errorf("destroyVerdict(%v, %v, %v) = %v, want %v", tc.live, tc.lastRead, tc.newer, got, tc.want)
			}
		})
	}
}

// The record of what a Create or Update wrote is per VPC and per scope, so a
// write to one VPC never marks another as taken.
func TestTheBindingLedgerIsPerVPC(t *testing.T) {
	var l bindingLedger
	here := clusterTarget{region: "r", project: "p"}
	l.wrote(here, "v1", []string{"a"}, "t1")
	if got := l.lookup(here, "v1"); strings.Join(got, ",") != "a" {
		t.Errorf("v1 = %v, want [a]", got)
	}
	if w, newer := l.newerWrite(here, "v1", "t1"); newer || w.groups != nil {
		t.Errorf("v1 seen by its own writer = %v, want nothing newer", w.groups)
	}
	for _, own := range []string{"t2", ""} {
		if w, newer := l.newerWrite(here, "v1", own); !newer || !slices.Equal(w.groups, []string{"a"}) {
			t.Errorf("v1 seen by %q = %v, want [a]", own, w.groups)
		}
	}
	for _, other := range []struct {
		target clusterTarget
		vpc    string
	}{{here, "v2"}, {clusterTarget{region: "r", project: "q"}, "v1"}, {clusterTarget{region: "s", project: "p"}, "v1"}} {
		if got := l.lookup(other.target, other.vpc); got != nil {
			t.Errorf("%v %s = %v, want nothing", other.target, other.vpc, got)
		}
	}
}

// Another configuration, or the console, set the VPC's binding after this
// instance last read it. Its destroy has to leave that binding on, say so,
// and still drop the instance, rather than put the VPC back on DEFAULT under
// whoever set it. A binding still as it was read is cleared as before.
func TestADestroyLeavesABindingSetElsewhere(t *testing.T) {
	for _, tc := range []struct {
		name      string
		live      string
		wantPosts int
	}{
		{"changed since the last read", `["theirs"]`, 0},
		{"as last read", `["mine"]`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkVPCBindingDestroy(t, tc.live, tc.wantPosts)
		})
	}
}

// bindingServer is one VPC, v1, whose binding a POST replaces and a GET
// reports, always settled. posted is told of every POST's body as it arrives,
// before it's applied. With a uid the VPC can be matched to a default group,
// and the project lists none, so it reads as a VPC without one.
type bindingServer struct {
	t             *testing.T
	mu            sync.Mutex
	groups        []string
	posted        chan []string
	uid           string
	receiptUID    string
	unsettledList bool
	withDefault   bool
}

func (b *bindingServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if strings.Contains(r.URL.Path, "/security-groups/") {
		// The VPC's own default group, the only group any test here reads.
		if _, err := w.Write([]byte(`{"id":"default","ownerKind":"vpc","state":"active"}`)); err != nil {
			b.t.Errorf("write: %v", err)
		}
		return
	}
	if strings.HasSuffix(r.URL.Path, "/security-groups") {
		b.serveGroupList(w)
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	uid := b.uid
	if r.Method == http.MethodPost {
		uid = b.applyPost(r)
		w.WriteHeader(http.StatusAccepted)
	}
	vpc := map[string]any{"id": "v1", "state": "active", "securityGroups": b.groups}
	if uid != "" {
		vpc["uid"] = uid
	}
	if err := json.NewEncoder(w).Encode(vpc); err != nil {
		b.t.Errorf("write: %v", err)
	}
}

func (b *bindingServer) serveGroupList(w http.ResponseWriter) {
	if b.withDefault {
		if err := json.NewEncoder(w).Encode(map[string]any{"securityGroups": []any{map[string]any{
			"id": "default", "ownerKind": "vpc", "ownerId": b.uid, "state": "active",
		}}, "totalCount": 1}); err != nil {
			b.t.Error(err)
		}
		return
	}
	body := `{"securityGroups":[],"totalCount":0}`
	if b.unsettledList {
		body = `{"securityGroups":[],"totalCount":1}`
	}
	if _, err := w.Write([]byte(body)); err != nil {
		b.t.Errorf("write: %v", err)
	}
}

func (b *bindingServer) applyPost(r *http.Request) string {
	var body struct {
		SecurityGroups []string `json:"securityGroups"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		b.t.Errorf("decode: %v", err)
	}
	if b.posted != nil {
		b.posted <- body.SecurityGroups
	}
	b.groups = body.SecurityGroups
	if len(b.groups) == 0 {
		b.groups = []string{"default"}
	}
	if b.receiptUID != "" {
		return b.receiptUID
	}
	return b.uid
}

func (b *bindingServer) holds() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.groups
}

func bindingValues(vpc string, groups ...string) map[string]tftypes.Value {
	vals := make([]tftypes.Value, len(groups))
	for i, id := range groups {
		vals[i] = str(id)
	}
	list := tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, vals)
	return map[string]tftypes.Value{
		"vpc": str(vpc), "region": str("test"), "project": str("test"),
		"security_groups": list, "attached": list,
	}
}

// Two instances under parallelism, one destroying its binding on v1 while the
// other creates one there with the same groups, as a swap of two bindings
// between two VPCs does. The destroy reads v1, finds its own list and decides
// to clear it. If the create's write and its record land between that
// decision and the destroy's write, the destroy wipes the binding the create
// just made. The interleaving is forced: the destroy pauses after deciding,
// starts the create, and waits until the create's write reaches the server or
// can't. Holding the VPC from the read to the write is what keeps it out.
func TestADestroyAndACreateOnOneVPCDoNotInterleave(t *testing.T) {
	server := &bindingServer{t: t, uid: identityHeld, withDefault: true, groups: []string{"g"}, posted: make(chan []string, 4)}
	ts := httptest.NewServer(server)
	defer ts.Close()
	meta := testClusterMeta(t, ts.URL, time.Minute)

	creator := withMeta(&vpcSecurityGroupsResource{}, meta)
	created := make(chan struct{})
	var createDiags diag.Diagnostics
	destroyer := &vpcSecurityGroupsResource{resourceConfig: resourceConfig{meta: meta}, beforeClear: func() {
		go func() {
			planRaw, s := testValue(t, creator, with(bindingValues("v1", "g"), map[string]tftypes.Value{
				"attached": tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, tftypes.UnknownValue),
			}))
			var resp resource.CreateResponse
			resp.State = tfsdk.State{Raw: tftypes.NewValue(planRaw.Type(), nil), Schema: s.Schema}
			creator.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}}, &resp)
			createDiags = resp.Diagnostics
			close(created)
		}()
		select {
		case <-server.posted:
			// The create got its write in, and is recording it now.
			<-created
		case <-time.After(200 * time.Millisecond):
		}
	}}

	stateRaw, s := testValue(t, destroyer, bindingValues("v1", "g"))
	var resp resource.DeleteResponse
	destroyer.Delete(context.Background(), heldDelete(t, tfsdk.State{Raw: stateRaw, Schema: s.Schema}, identityHeld), &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("delete failed: %v", resp.Diagnostics)
	}
	select {
	case <-created:
		if createDiags.HasError() {
			t.Fatalf("create failed: %v", createDiags)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the create never finished")
	}
	if got := server.holds(); strings.Join(got, ",") != "g" {
		t.Errorf("v1 holds %v after the destroy and the create, want [g]", got)
	}
}

// With create_before_destroy and a new binding of [], the platform reports the
// VPC's default group, and that's what the old destroy finds. Clearing it
// would change nothing, so there's nothing to warn about and nothing to send.
func TestADestroyThatFindsOnlyTheDefaultSaysNothing(t *testing.T) {
	server := &bindingServer{t: t, groups: []string{"default"}}
	ts := httptest.NewServer(server)
	defer ts.Close()
	r := withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, ts.URL, time.Minute))
	vpcBindingsOf(r.meta).wrote(clusterTarget{region: "test", project: "test"}, "v1", []string{"default"}, "newer")
	server.posted = make(chan []string, 1)

	stateRaw, s := testValue(t, r, bindingValues("v1", "g"))
	var resp resource.DeleteResponse
	r.Delete(context.Background(), resource.DeleteRequest{State: tfsdk.State{Raw: stateRaw, Schema: s.Schema}}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("delete failed: %v", resp.Diagnostics)
	}
	if len(resp.Diagnostics.Warnings()) != 0 {
		t.Errorf("warned about a VPC already on its default: %v", resp.Diagnostics)
	}
	if len(server.posted) != 0 {
		t.Error("wrote to a VPC already on its default")
	}
}

// bindingProvider is one configured provider serving the bindingServer, the
// way `terraform test` configures a provider block once and reuses it for
// every run and the teardown. It goes through the protocol because the
// private state a write leaves for its own destroy is carried by the
// framework, not by Create or Delete.
func bindingProvider(t *testing.T, server *bindingServer) (tfprotov6.ProviderServer, tftypes.Object) {
	t.Helper()
	ctx := context.Background()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/auth/token") {
			writeJSON(w, map[string]any{"access_token": "t", "token_type": "Bearer", "expires_in": 900})
			return
		}
		server.ServeHTTP(w, r)
	}))
	t.Cleanup(api.Close)

	p := &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}
	ps, err := providerserver.NewProtocol6WithError(p)()
	if err != nil {
		t.Fatal(err)
	}
	schemas, err := ps.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	config := nullObjectWith(t, schemas.Provider.ValueType(), map[string]string{
		"endpoint": api.URL, "region": "test", "project": "test",
	})
	configured, err := ps.ConfigureProvider(ctx, &tfprotov6.ConfigureProviderRequest{Config: config})
	if err != nil || len(diagnosticErrors(configured.Diagnostics)) > 0 {
		t.Fatalf("configure: %v %v", err, diagnosticErrors(configured.Diagnostics))
	}
	obj, ok := schemas.ResourceSchemas[ResourceName(vpcSecurityGroupsResourceSuffix)].ValueType().(tftypes.Object)
	if !ok {
		t.Fatal("the binding schema isn't an object")
	}
	return ps, obj
}

// bindingApply sends one ApplyResourceChange for the binding on v1 and fails
// the test on an error. groups nil is a destroy.
func bindingApply(t *testing.T, ps tfprotov6.ProviderServer, obj tftypes.Object, prior *tfprotov6.DynamicValue, private []byte, groups []string) *tfprotov6.ApplyResourceChangeResponse {
	t.Helper()
	resp := bindingChange(t, ps, obj, prior, private, groups)
	if errs := diagnosticErrors(resp.Diagnostics); len(errs) > 0 {
		t.Fatalf("apply: %v", errs)
	}
	return resp
}

func bindingChange(t *testing.T, ps tfprotov6.ProviderServer, obj tftypes.Object, prior *tfprotov6.DynamicValue, private []byte, groups []string) *tfprotov6.ApplyResourceChangeResponse {
	t.Helper()
	nullValue := func() *tfprotov6.DynamicValue {
		dv, err := tfprotov6.NewDynamicValue(obj, tftypes.NewValue(obj, nil))
		if err != nil {
			t.Fatal(err)
		}
		return &dv
	}
	if prior == nil {
		prior = nullValue()
	}
	planned := nullValue()
	if groups != nil {
		vals := map[string]tftypes.Value{}
		for name, at := range obj.AttributeTypes {
			vals[name] = tftypes.NewValue(at, nil)
		}
		list := make([]tftypes.Value, len(groups))
		for i, g := range groups {
			list[i] = tftypes.NewValue(tftypes.String, g)
		}
		vals["vpc"] = tftypes.NewValue(tftypes.String, "v1")
		vals["region"] = tftypes.NewValue(tftypes.String, "test")
		vals["project"] = tftypes.NewValue(tftypes.String, "test")
		vals["security_groups"] = tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, list)
		vals["attached"] = tftypes.NewValue(obj.AttributeTypes["attached"], tftypes.UnknownValue)
		dv, err := tfprotov6.NewDynamicValue(obj, tftypes.NewValue(obj, vals))
		if err != nil {
			t.Fatal(err)
		}
		planned = &dv
	}
	resp, err := ps.ApplyResourceChange(context.Background(), &tfprotov6.ApplyResourceChangeRequest{
		TypeName:       ResourceName(vpcSecurityGroupsResourceSuffix),
		PriorState:     prior,
		PlannedState:   planned,
		Config:         planned,
		PlannedPrivate: private,
	})
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// One configured provider creates a binding and later destroys it, as a
// `terraform test` file does across its runs and teardown. The ledger then
// holds the very list the destroy finds, but this instance wrote it, so the
// destroy is clearing its own binding and has to send the empty list. A
// replacement's new instance writing the same list is still left alone.
func TestADestroyClearsABindingItWroteItself(t *testing.T) {
	t.Run("its own write", func(t *testing.T) {
		server := &bindingServer{t: t, uid: identityHeld, withDefault: true, groups: []string{"default"}}
		ps, obj := bindingProvider(t, server)

		created := bindingApply(t, ps, obj, nil, nil, []string{"g"})
		destroyed := bindingApply(t, ps, obj, created.NewState, created.Private, nil)

		if got := server.holds(); strings.Join(got, ",") != "default" {
			t.Errorf("v1 holds %v after its own destroy, want [default]", got)
		}
		for _, d := range destroyed.Diagnostics {
			t.Errorf("destroy said %q: %s", d.Summary, d.Detail)
		}
	})
	t.Run("a newer instance's write of the same groups", func(t *testing.T) {
		server := &bindingServer{t: t, uid: identityHeld, withDefault: true, groups: []string{"default"}}
		ps, obj := bindingProvider(t, server)

		old := bindingApply(t, ps, obj, nil, nil, []string{"g"})
		bindingApply(t, ps, obj, nil, nil, []string{"g"})
		bindingApply(t, ps, obj, old.NewState, old.Private, nil)

		if got := server.holds(); strings.Join(got, ",") != "g" {
			t.Errorf("v1 holds %v after the old instance's destroy, want [g]", got)
		}
	})
}

func TestDestroyKeepsAcceptedWrite(t *testing.T) {
	for _, tc := range []struct {
		name     string
		replaced bool
	}{
		{"held UID", false},
		{"replacement with legacy state", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkOtherBindingDestroy(t, tc.replaced)
		})
	}
}

func checkOtherBindingDestroy(t *testing.T, replaced bool) {
	t.Helper()
	plat := &bindingServer{
		t: t, groups: []string{"default"}, posted: make(chan []string, 4),
		uid: heldUpdateUID, unsettledList: true,
	}
	first, obj := bindingProvider(t, plat)
	older := bindingApply(t, first, obj, nil, nil, []string{"g"})
	newer := bindingApply(t, first, obj, nil, nil, []string{"h"})
	if len(plat.posted) != 2 {
		t.Fatalf("the two creates sent %d POSTs, want 2", len(plat.posted))
	}
	<-plat.posted
	<-plat.posted

	current, obj := bindingProvider(t, plat)
	plat.mu.Lock()
	plat.receiptUID = otherUpdateUID
	plat.mu.Unlock()
	updated := bindingChange(t, current, obj, newer.NewState, newer.Private, []string{"g"})
	if errs := diagnosticErrors(updated.Diagnostics); len(errs) != 1 ||
		!strings.Contains(errs[0], "Could not confirm the VPC for the binding update") {
		t.Fatalf("update diagnostics = %v, want conflicting receipt error", updated.Diagnostics)
	}
	if len(plat.posted) != 1 {
		t.Fatalf("update sent %d POSTs, want 1", len(plat.posted))
	}
	if want := []string{"g"}; !slices.Equal(<-plat.posted, want) {
		t.Fatalf("update did not write %v", want)
	}

	private, held := older.Private, older.NewState
	plat.mu.Lock()
	plat.receiptUID = ""
	if replaced {
		plat.uid = otherUpdateUID
		private = nil
		row, err := held.Unmarshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		legacy, err := tfprotov6.NewDynamicValue(obj, withValues(t, row, map[string]tftypes.Value{"uid": tftypes.NewValue(tftypes.String, nil)}))
		if err != nil {
			t.Fatal(err)
		}
		held = &legacy
	}
	plat.mu.Unlock()
	destroyed := bindingApply(t, current, obj, held, private, nil)
	if posts := len(plat.posted); posts != 0 {
		t.Errorf("destroy sent %d POSTs, first body groups %v", posts, <-plat.posted)
	}
	if got := plat.holds(); !slices.Equal(got, []string{"g"}) {
		t.Errorf("VPC holds %v after destroy, want [g]", got)
	}
	diags := destroyed.Diagnostics
	if len(diags) != 1 || diags[0].Severity != tfprotov6.DiagnosticSeverityWarning ||
		diags[0].Summary != "Left the VPC binding after a newer write" ||
		!strings.Contains(diags[0].Detail, "the provider could not confirm it") {
		t.Errorf("destroy diagnostics = %v, want one warning about the unconfirmed newer write", diags)
	}
}

// lookup is the groups last written to the VPC in this run, by any instance.
func (l *bindingLedger) lookup(target clusterTarget, vpc string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.byVPC[bindingKey(target, vpc)].groups
}

func checkVPCBindingPlanWarning(t *testing.T, r *vpcSecurityGroupsResource, prior, change map[string]tftypes.Value, warns bool) {
	t.Helper()
	resp := planOf(t, r, prior, with(prior, change))
	if resp.Diagnostics.HasError() {
		t.Fatalf("plan failed: %v", resp.Diagnostics)
	}
	got := wideningWarning(resp.Diagnostics)
	if warns && (got == "" || !strings.Contains(got, `"v1"`)) {
		t.Errorf("no widening warning naming the old VPC in %v", resp.Diagnostics)
	}
	if !warns && got != "" {
		t.Errorf("an in-place plan warned: %s", got)
	}
}

func TestADestroyRechecksTheBindingAfterABusyWait(t *testing.T) {
	backend := &bindingServer{t: t, uid: identityHeld, withDefault: true, groups: []string{"mine"}}
	posts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/vpcs/v1") {
			backend.ServeHTTP(w, r)
			return
		}
		posts++
		if posts > 1 {
			backend.ServeHTTP(w, r)
			return
		}
		backend.mu.Lock()
		backend.groups = []string{"theirs"}
		backend.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		if _, err := w.Write([]byte(`{"error":{"code":409,"message":"busy","details":[{"reason":"CONFLICT_IN_USE"}]}}`)); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()

	r := withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, server.URL, time.Minute))
	stateRaw, s := testValue(t, r, bindingValues("v1", "mine"))
	var resp resource.DeleteResponse
	r.Delete(context.Background(), heldDelete(t, tfsdk.State{Raw: stateRaw, Schema: s.Schema}, identityHeld), &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("delete failed: %v", resp.Diagnostics)
	}
	if posts != 1 {
		t.Errorf("binding changed during the busy wait, sent %d clears, want 1", posts)
	}
	foundWarning := false
	for _, warning := range resp.Diagnostics.Warnings() {
		foundWarning = foundWarning || warning.Summary() == "Left a binding this resource no longer holds"
	}
	if !foundWarning {
		t.Errorf("missing changed-binding warning: %v", resp.Diagnostics)
	}
}

func transportResendServer(t *testing.T, backend *bindingServer, posts *int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/vpcs/v1") {
			backend.ServeHTTP(w, r)
			return
		}
		*posts++
		if *posts == 1 {
			backend.mu.Lock()
			backend.groups = []string{"theirs"}
			backend.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			if _, err := w.Write([]byte(`{"error":{"code":429,"message":"later"}}`)); err != nil {
				t.Error(err)
			}
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Error("the test server can't drop the retried connection")
			return
		}
		conn, _, err := hijacker.Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
}

func TestADestroyRechecksTheBindingBeforeATransportResend(t *testing.T) {
	backend := &bindingServer{t: t, uid: identityHeld, withDefault: true, groups: []string{"mine"}}
	posts := 0
	server := transportResendServer(t, backend, &posts)
	defer server.Close()

	client, err := k0rdent.New(server.URL, k0rdent.WithTransport(noWaitRetry(testTransport(t))))
	if err != nil {
		t.Fatal(err)
	}
	meta := &Meta{Client: client, Region: "test", Project: "test", Wait: waitConfig{Timeout: time.Minute, Interval: time.Microsecond}}
	r := withMeta(&vpcSecurityGroupsResource{}, meta)
	stateRaw, s := testValue(t, r, bindingValues("v1", "mine"))
	var resp resource.DeleteResponse
	r.Delete(context.Background(), heldDelete(t, tfsdk.State{Raw: stateRaw, Schema: s.Schema}, identityHeld), &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("delete failed: %v", resp.Diagnostics)
	}
	if posts != 1 {
		t.Errorf("binding changed before the transport resend, sent %d clears, want 1", posts)
	}
	foundWarning := false
	for _, warning := range resp.Diagnostics.Warnings() {
		foundWarning = foundWarning || warning.Summary() == "Left a binding this resource no longer holds"
	}
	if !foundWarning {
		t.Errorf("missing changed-binding warning: %v", resp.Diagnostics)
	}
}

func checkVPCBindingDestroy(t *testing.T, held string, wantPosts int) {
	t.Helper()
	posts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/security-groups") {
			(&bindingServer{t: t, uid: identityHeld, withDefault: true}).serveGroupList(w)
			return
		}
		live := held
		if r.Method == http.MethodPost {
			posts++
			live = `["default"]`
			w.WriteHeader(http.StatusAccepted)
		}
		if _, err := w.Write([]byte(`{"id":"v1","uid":"` + identityHeld + `","state":"active","securityGroups":` + live + `}`)); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	defer server.Close()

	r := withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, server.URL, time.Minute))
	list := func(ids ...string) tftypes.Value {
		vals := make([]tftypes.Value, len(ids))
		for i, id := range ids {
			vals[i] = str(id)
		}
		return tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, vals)
	}
	stateRaw, s := testValue(t, r, map[string]tftypes.Value{
		"vpc": str("v1"), "region": str("test"), "project": str("test"),
		"security_groups": list("mine"), "attached": list("mine"),
	})
	var resp resource.DeleteResponse
	r.Delete(context.Background(), heldDelete(t, tfsdk.State{Raw: stateRaw, Schema: s.Schema}, identityHeld), &resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("delete failed: %v", resp.Diagnostics)
	}
	if posts != wantPosts {
		t.Errorf("sent %d writes, want %d", posts, wantPosts)
	}
	left := false
	for _, d := range resp.Diagnostics.Warnings() {
		left = left || strings.Contains(d.Detail(), "[theirs]")
	}
	if left != (wantPosts == 0) {
		t.Errorf("warning naming what was left = %v, want %v: %v", left, wantPosts == 0, resp.Diagnostics)
	}
}

// A binding write refused until the wait ends is reported as a wait that ran
// out, with the platform's own refusal, whether it attaches groups or hands
// the VPC back on a destroy. Reported as a bare 409, it would read as a write
// the platform turned down for good.
func TestABindingWaitThatRunsOutReportsTheRefusal(t *testing.T) {
	for name, write := range map[string]func(*testing.T, *vpcSecurityGroupsResource) diag.Diagnostics{
		"attach": attachToNear, "destroy": destroyOnNear,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newBusyFake(t)
				f.refusals[nearVPC] = 1
				f.reads[nearVPC] = []string{"updating"}
				f.extra[nearVPC] = map[string]any{"uid": identityHeld, "securityGroups": []any{"g1"}}
				diags := write(t, withMeta(&vpcSecurityGroupsResource{}, shortWaitMeta(t, f)))
				assertConflictReported(t, diags)
				if detail := diags.Errors()[0].Detail(); !strings.Contains(detail, "timed out waiting") {
					t.Errorf("the error doesn't say the wait ran out:\n%s", detail)
				}
			})
		})
	}
}

// shortWaitMeta is a Meta whose client calls f in memory, which a synctest
// bubble needs, and whose waits run out after 50ms.
func shortWaitMeta(t *testing.T, f *busyFake) *Meta {
	t.Helper()
	client, err := k0rdent.NewClientWithResponses("http://test.invalid", k0rdent.WithHTTPClient(doerFunc(func(req *http.Request) (*http.Response, error) {
		recorder := httptest.NewRecorder()
		f.handle(recorder, req)
		return recorder.Result(), nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	return &Meta{Client: client, Region: "test", Project: "test",
		Wait: waitConfig{Timeout: 50 * time.Millisecond, Interval: 10 * time.Millisecond}}
}

func attachToNear(t *testing.T, r *vpcSecurityGroupsResource) diag.Diagnostics {
	t.Helper()
	return attachG1(t, r, "near")
}

func attachG1(t *testing.T, r *vpcSecurityGroupsResource, vpc string) diag.Diagnostics {
	t.Helper()
	g1 := tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, []tftypes.Value{str("g1")})
	raw, s := testValue(t, r, map[string]tftypes.Value{
		"vpc": str(vpc), "region": str("test"), "project": str("test"), "security_groups": g1,
	})
	dst := tfsdk.State{Raw: tftypes.NewValue(raw.Type(), nil), Schema: s.Schema}
	resp := resource.CreateResponse{State: dst}
	freshPrivate(t, &resp.Private, nil)
	r.Create(t.Context(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: raw, Schema: s.Schema}}, &resp)
	return resp.Diagnostics
}

func destroyOnNear(t *testing.T, r *vpcSecurityGroupsResource) diag.Diagnostics {
	t.Helper()
	raw, s := testValue(t, r, map[string]tftypes.Value{"vpc": str("near"), "region": str("test"), "project": str("test")})
	resp := resource.DeleteResponse{State: tfsdk.State{Raw: raw, Schema: s.Schema}}
	r.Delete(context.Background(), heldDelete(t, resp.State, identityHeld), &resp)
	return resp.Diagnostics
}

// A destroy puts the VPC back on its DEFAULT group, so the plan's warning says
// what that group lets through. That's the filter the reader is agreeing to.
func TestTheDestroyWarningSaysWhatTheDefaultGroupPermits(t *testing.T) {
	got := bindingDestroyWarning(t)
	if !strings.Contains(got, "permits traffic between the VPC's own subnet prefixes and nothing else") {
		t.Errorf("the destroy warning doesn't say what the DEFAULT group permits: %s", got)
	}
}

// bindingDestroyWarning is the warning a plan to destroy the binding on v1
// carries when the provider has no client to read the VPC's default group with.
func bindingDestroyWarning(t *testing.T) string {
	t.Helper()
	r := withMeta(&vpcSecurityGroupsResource{}, &Meta{Region: "test", Project: "test"})
	stateRaw, s := testValue(t, r, bindingValues("v1", "sg-a"))
	gone := tftypes.NewValue(stateRaw.Type(), nil)
	resp := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Raw: gone, Schema: s.Schema}}
	r.ModifyPlan(context.Background(), resource.ModifyPlanRequest{
		Config: tfsdk.Config{Raw: gone, Schema: s.Schema},
		Plan:   tfsdk.Plan{Raw: gone, Schema: s.Schema},
		State:  tfsdk.State{Raw: stateRaw, Schema: s.Schema},
	}, &resp)
	return wideningWarning(resp.Diagnostics)
}

// A plan that can't read whether the VPC has a default group can't promise the
// destroy takes the groups off, because a VPC without one keeps them. The
// warning says so rather than describe only the usual outcome.
func TestADestroyWarningThatCannotSeeADefaultGroupSaysTheGroupsMayStay(t *testing.T) {
	got := bindingDestroyWarning(t)
	if !strings.Contains(got, "If the VPC turns out to have no default group") {
		t.Errorf("the destroy warning doesn't say the groups may stay on the VPC: %s", got)
	}
}

// A VPC made in the same apply isn't known when the binding is planned, so the
// plan can't warn that it has no default group. The create reads the VPC once
// the binding is written, and gives the warning then.
func TestACreateOnAVPCWithNoDefaultGroupWarnsAfterTheWrite(t *testing.T) {
	server := &bindingServer{t: t, groups: []string{"default"}, uid: "00000000-0000-4000-8000-0000000000aa"}
	ts := httptest.NewServer(server)
	defer ts.Close()
	resp := createBindingOnV1(t, withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, ts.URL, time.Minute)))
	for _, w := range resp.Diagnostics.Warnings() {
		if w.Summary() == "This binding can't be taken off the VPC later" {
			return
		}
	}
	t.Errorf("the create didn't warn that the VPC has no default group: %v", resp.Diagnostics)
}

// The read for the no-default-group warning is part of the create, so it stops
// when the create's timeout does instead of holding the apply past it.
func TestEveryRequestOfABindingCreateRunsUnderItsTimeout(t *testing.T) {
	ts := httptest.NewServer(&bindingServer{t: t, groups: []string{"default"}, uid: "00000000-0000-4000-8000-0000000000aa"})
	defer ts.Close()
	seen := &deadlineRecorder{base: testTransport(t)}
	client, err := k0rdent.New(ts.URL, k0rdent.WithTransport(seen))
	if err != nil {
		t.Fatalf("new test client: %v", err)
	}
	createBindingOnV1(t, withMeta(&vpcSecurityGroupsResource{}, &Meta{Client: client, Region: "test", Project: "test",
		Wait: waitConfig{Timeout: time.Minute, Interval: time.Microsecond}}))
	for _, s := range seen.sent {
		if !s.bounded {
			t.Errorf("%s was sent without the create's deadline", s.request)
		}
	}
}

// createBindingOnV1 runs a Create of the binding of g on v1 and fails the test
// on an error.
func createBindingOnV1(t *testing.T, r *vpcSecurityGroupsResource) resource.CreateResponse {
	t.Helper()
	resp := runBindingCreateOnV1(t, r)
	if resp.Diagnostics.HasError() {
		t.Fatalf("create failed: %v", resp.Diagnostics)
	}
	return resp
}

func runBindingCreateOnV1(t *testing.T, r *vpcSecurityGroupsResource) resource.CreateResponse {
	t.Helper()
	planRaw, s := testValue(t, r, with(bindingValues("v1", "g"), map[string]tftypes.Value{
		"attached": tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, tftypes.UnknownValue),
	}))
	resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(planRaw.Type(), nil), Schema: s.Schema}}
	freshPrivate(t, &resp.Private, nil)
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}}, &resp)
	return resp
}

// The binding's create keeps the uid of the VPC it wrote to, so the first
// refresh can already tell that VPC from one made later under the same id.
func TestABindingCreateRecordsTheUIDOfItsVPC(t *testing.T) {
	const uid = "00000000-0000-4000-8000-0000000000aa"
	server := &bindingServer{t: t, groups: []string{"default"}, uid: uid}
	ts := httptest.NewServer(server)
	defer ts.Close()
	resp := createBindingOnV1(t, withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, ts.URL, time.Minute)))
	if held, _ := heldObject(context.Background(), resp.Private, "x"); held != uid {
		t.Errorf("recorded uid = %q, want the VPC's %q", held, uid)
	}
}

func TestABindingCreateRecordsTheUIDBeforeSettling(t *testing.T) {
	const (
		acceptedUID    = "00000000-0000-4000-8000-0000000000aa"
		replacementUID = "00000000-0000-4000-8000-0000000000bb"
	)
	settling := true
	posts := 0
	backend := &bindingServer{t: t, groups: []string{"default"}, uid: acceptedUID}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backend.mu.Lock()
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/vpcs/v1") {
			posts++
		}
		stillSettling := settling && posts > 0
		backend.mu.Unlock()
		if stillSettling && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/vpcs/v1") {
			writeTestError(t, w, http.StatusForbidden, "settlement read refused")
			return
		}
		backend.ServeHTTP(w, r)
	}))
	defer server.Close()
	r := withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, server.URL, time.Minute))
	created := runBindingCreateOnV1(t, r)
	if !created.Diagnostics.HasError() || !strings.Contains(diagText(created.Diagnostics), "settlement read refused") {
		t.Fatalf("the create did not reach the refused settlement read: %v", created.Diagnostics)
	}
	if held := heldUID(context.Background(), created.Private); held != acceptedUID {
		t.Errorf("accepted create that failed to settle held UID %q, want %q", held, acceptedUID)
	}

	backend.mu.Lock()
	settling = false
	posts = 0
	backend.uid = replacementUID
	backend.groups = []string{"mine"}
	backend.mu.Unlock()
	stateRaw, _ := testValue(t, r, bindingValues("v1", "mine"))
	created.State.Raw = stateRaw
	var destroyed resource.DeleteResponse
	r.Delete(context.Background(), resource.DeleteRequest{State: created.State, Private: created.Private}, &destroyed)
	backend.mu.Lock()
	postCount := posts
	backend.mu.Unlock()
	if postCount != 0 {
		t.Errorf("destroy sent %d clears to the replacement VPC, want 0", postCount)
	}
}

func TestAnAcceptedEmptyCreateRecordsDefaultBeforeSettling(t *testing.T) {
	const acceptedUID = "00000000-0000-4000-8000-0000000000aa"
	settling := true
	posts := 0
	backend := &bindingServer{t: t, groups: []string{"default"}, uid: acceptedUID}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backend.mu.Lock()
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/vpcs/v1") {
			posts++
		}
		stillSettling := settling && posts > 0
		backend.mu.Unlock()
		if stillSettling && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/vpcs/v1") {
			writeTestError(t, w, http.StatusForbidden, "settlement read refused")
			return
		}
		backend.ServeHTTP(w, r)
	}))
	defer server.Close()
	r := withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, server.URL, time.Minute))
	planRaw, s := testValue(t, r, with(bindingValues("v1"), map[string]tftypes.Value{
		"attached": tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, tftypes.UnknownValue),
	}))
	created := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(planRaw.Type(), nil), Schema: s.Schema}}
	freshPrivate(t, &created.Private, nil)
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}}, &created)
	if !created.Diagnostics.HasError() || !strings.Contains(diagText(created.Diagnostics), "settlement read refused") {
		t.Fatalf("the create did not reach the refused settlement read: %v", created.Diagnostics)
	}
	var partial vpcSecurityGroupsModel
	if d := created.State.Get(context.Background(), &partial); d.HasError() {
		t.Fatal(d)
	}
	var attached []string
	if d := partial.Attached.ElementsAs(context.Background(), &attached, false); d.HasError() {
		t.Fatal(d)
	}
	if !slices.Equal(attached, []string{"default"}) {
		t.Fatalf("partial state attached = %v, want the accepted default group", attached)
	}

	backend.mu.Lock()
	settling = false
	posts = 0
	backend.groups = []string{"theirs"}
	backend.mu.Unlock()
	var destroyed resource.DeleteResponse
	r.Delete(context.Background(), resource.DeleteRequest{State: created.State, Private: created.Private}, &destroyed)
	backend.mu.Lock()
	postCount := posts
	backend.mu.Unlock()
	if postCount != 0 {
		t.Errorf("destroy sent %d clears after another binding replaced the accepted default, want 0", postCount)
	}
}

// The check before a destroy's write can't always tell that a VPC has no
// default group: the group list is incomplete. The platform's
// refusal of the empty list is then the first sign of it, and the destroy
// treats it as the check would have, leaving the groups on and remembering
// where, so a delete of one of them in the same run waits for the VPC to go.
func TestADestroyRefusedForNoDefaultGroupLeavesTheGroupsOn(t *testing.T) {
	server := &bindingServer{t: t, uid: identityHeld, unsettledList: true, groups: []string{"g"}}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			server.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		if _, err := w.Write([]byte(`{"error":{"code":409,"message":"conflict: vpc \"v1\" has no default security group ` +
			`to fall back to, so its groups cannot be cleared; attach a group explicitly","details":[{"reason":"CONFLICT_IN_USE"}]}}`)); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	defer ts.Close()
	r := withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, ts.URL, time.Minute))
	stateRaw, s := testValue(t, r, bindingValues("v1", "g"))
	var resp resource.DeleteResponse
	r.Delete(context.Background(), heldDelete(t, tfsdk.State{Raw: stateRaw, Schema: s.Schema}, identityHeld), &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("the destroy failed on a VPC with no default group: %v", resp.Diagnostics)
	}
	if left := vpcBindingsOf(r.meta).leftHolding(clusterTarget{region: "test", project: "test"}, "g"); strings.Join(left, ",") != "v1" {
		t.Errorf("g is remembered as left on %v, want [v1]", left)
	}
}

func TestBindingDeleteWithUnsettledListReturnsVPCToDefault(t *testing.T) {
	server := &bindingServer{t: t, groups: []string{"g"}, uid: "00000000-0000-4000-8000-0000000000aa"}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/security-groups") {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write([]byte(`{"securityGroups":[],"totalCount":1}`)); err != nil {
				t.Errorf("write: %v", err)
			}
			return
		}
		server.ServeHTTP(w, r)
	}))
	defer ts.Close()
	r := withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, ts.URL, time.Minute))
	stateRaw, s := testValue(t, r, bindingValues("v1", "g"))
	var resp resource.DeleteResponse
	r.Delete(context.Background(), heldDelete(t, tfsdk.State{Raw: stateRaw, Schema: s.Schema}, server.uid), &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("the destroy failed when the default group list never settled: %v", resp.Diagnostics)
	}
	if got := strings.Join(server.holds(), ","); got != "default" {
		t.Errorf("the VPC holds %q, want its default group after an inconclusive list", got)
	}
}

// A VPC deleted with its cluster before the binding's destroy runs has nothing
// left to clear. The destroy finds it gone, writes nothing and reports nothing.
func TestADestroyOfABindingWhoseVPCIsGoneSaysNothing(t *testing.T) {
	f := newBusyFake(t)
	diags := destroyOnNear(t, withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, f.serve().URL, time.Minute)))
	if len(diags) != 0 {
		t.Errorf("the destroy of a binding on a VPC that's gone said: %v", diags)
	}
	if got := f.sent(nearVPC); got != 0 {
		t.Errorf("the destroy wrote %d times to a VPC that's gone", got)
	}
}

// A destroy holds its VPC from the read to the write and no longer. While it
// waits for the VPC to settle, another instance can take the VPC, so a write
// from that instance isn't kept back for as long as the wait runs.
func TestADestroyWaitingForTheVPCToSettleNoLongerHoldsIt(t *testing.T) {
	server := &bindingServer{t: t, uid: identityHeld, withDefault: true, groups: []string{"g"}, posted: make(chan []string, 1)}
	var r *vpcSecurityGroupsResource
	ready, free := make(chan struct{}), make(chan bool, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		<-ready
		if req.Method == http.MethodGet && len(server.posted) == 1 {
			<-server.posted
			free <- takenWithin(vpcBindingsOf(r.meta), time.Second)
		}
		server.ServeHTTP(w, req)
	}))
	defer ts.Close()
	r = withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, ts.URL, time.Minute))
	close(ready)

	stateRaw, s := testValue(t, r, bindingValues("v1", "g"))
	var resp resource.DeleteResponse
	r.Delete(context.Background(), heldDelete(t, tfsdk.State{Raw: stateRaw, Schema: s.Schema}, identityHeld), &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("delete failed: %v", resp.Diagnostics)
	}
	if !<-free {
		t.Error("the destroy still held the VPC while it waited for it to settle")
	}
}

// takenWithin reports whether v1 can be held within d, and lets go of it.
func takenWithin(l *bindingLedger, d time.Duration) bool {
	got := make(chan struct{})
	go func() {
		l.hold(clusterTarget{region: "test", project: "test"}, "v1")()
		close(got)
	}()
	select {
	case <-got:
		return true
	case <-time.After(d):
		return false
	}
}

func TestBindingRefreshAcceptsOmittedGroupsButDestroyRequiresEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, field     string
		recheck, refuse bool
	}{
		{name: "initial missing", refuse: true},
		{name: "initial null", field: `,"securityGroups":null`, refuse: true},
		{name: "initial empty", field: `,"securityGroups":[]`},
		{name: "recheck missing", recheck: true, refuse: true},
		{name: "recheck null", field: `,"securityGroups":null`, recheck: true, refuse: true},
		{name: "recheck empty", field: `,"securityGroups":[]`, recheck: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, reads, posts := sparseBindingServer(t, tc.field, tc.recheck)
			defer server.Close()
			r := withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, server.URL, time.Minute))
			raw, schema := testValue(t, r, bindingValues("v1", "mine"))
			state := tfsdk.State{Raw: raw, Schema: schema.Schema}
			destroyState, wantReads := refreshEmptyBinding(t, r, state), int32(2)
			if tc.recheck {
				destroyState, wantReads = state, 3
			}

			var destroy resource.DeleteResponse
			r.Delete(t.Context(), heldDelete(t, destroyState, "00000000-0000-4000-8000-000000000001"), &destroy)
			if posts.Load() != 0 || reads.Load() != wantReads || destroy.Diagnostics.HasError() != tc.refuse {
				t.Fatalf("destroy sent %d writes after %d reads, diagnostics %v", posts.Load(), reads.Load(), destroy.Diagnostics)
			}
		})
	}
}

func sparseBindingServer(t *testing.T, field string, recheck bool) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	var reads, posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.Method == http.MethodPost {
			posts.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if strings.HasSuffix(req.URL.Path, "/security-groups") {
			if _, err := w.Write([]byte(`{"securityGroups":[{"id":"default","ownerKind":"vpc","ownerId":"00000000-0000-4000-8000-000000000001"}],"totalCount":1}`)); err != nil {
				t.Errorf("write: %v", err)
			}
			return
		}
		reported := field
		if reads.Add(1) == 2 && recheck {
			reported = `,"securityGroups":["mine"]`
		}
		if _, err := w.Write([]byte(`{"id":"v1","uid":"00000000-0000-4000-8000-000000000001","state":"active"` + reported + `}`)); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	return server, &reads, &posts
}

func refreshEmptyBinding(t *testing.T, r *vpcSecurityGroupsResource, state tfsdk.State) tfsdk.State {
	t.Helper()
	read := resource.ReadResponse{State: state}
	setHeldUID(t, &read.Private, "00000000-0000-4000-8000-000000000001")
	r.Read(t.Context(), resource.ReadRequest{Private: read.Private, State: state}, &read)
	if read.Diagnostics.HasError() {
		t.Fatalf("refresh refused omitted groups: %v", read.Diagnostics)
	}
	var attached, configured types.List
	d := read.State.GetAttribute(t.Context(), path.Root("attached"), &attached)
	d.Append(read.State.GetAttribute(t.Context(), path.Root("security_groups"), &configured)...)
	empty := types.ListValueMust(types.StringType, nil)
	if d.HasError() || !attached.Equal(empty) || !configured.Equal(empty) {
		t.Fatalf("refresh set attached %v, configured %v, diagnostics %v", attached, configured, d)
	}
	return read.State
}

func TestCreateRecordsItsBindingBeforeAnOlderDestroyReads(t *testing.T) {
	server := &bindingServer{t: t, groups: []string{"g"}, posted: make(chan []string, 2), uid: "00000000-0000-4000-8000-0000000000aa", withDefault: true}
	ts := httptest.NewServer(server)
	defer ts.Close()
	meta := testClusterMeta(t, ts.URL, time.Minute)

	written, record := make(chan struct{}), make(chan struct{})
	creator := &vpcSecurityGroupsResource{resourceConfig: resourceConfig{meta: meta}, afterBindingWrite: func() {
		close(written)
		<-record
	}}
	created := make(chan diag.Diagnostics, 1)
	go func() {
		planRaw, s := testValue(t, creator, with(bindingValues("v1", "g"), map[string]tftypes.Value{
			"attached": tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, tftypes.UnknownValue),
		}))
		var resp resource.CreateResponse
		resp.State = tfsdk.State{Raw: tftypes.NewValue(planRaw.Type(), nil), Schema: s.Schema}
		creator.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}}, &resp)
		created <- resp.Diagnostics
	}()
	select {
	case <-written:
	case <-time.After(10 * time.Second):
		t.Fatal("the create never reached its accepted write")
	}
	if groups := <-server.posted; strings.Join(groups, ",") != "g" {
		t.Fatalf("the create wrote %v, want [g]", groups)
	}

	destroyer := withMeta(&vpcSecurityGroupsResource{}, meta)
	stateRaw, s := testValue(t, destroyer, bindingValues("v1", "g"))
	destroyed := make(chan diag.Diagnostics, 1)
	go func() {
		var resp resource.DeleteResponse
		destroyer.Delete(context.Background(), heldDelete(t, tfsdk.State{Raw: stateRaw, Schema: s.Schema}, identityHeld), &resp)
		destroyed <- resp.Diagnostics
	}()

	clearedBeforeRecord := false
	select {
	case groups := <-server.posted:
		clearedBeforeRecord = len(groups) == 0
	case <-time.After(200 * time.Millisecond):
	}
	close(record)
	select {
	case diags := <-created:
		if diags.HasError() {
			t.Fatalf("create failed: %v", diags)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the create never finished")
	}
	select {
	case diags := <-destroyed:
		if diags.HasError() {
			t.Fatalf("delete failed: %v", diags)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the delete never finished")
	}
	if clearedBeforeRecord {
		t.Error("the older destroy cleared the accepted write before its binding was recorded")
	}
	if got := server.holds(); strings.Join(got, ",") != "g" {
		t.Errorf("v1 holds %v after the create and older destroy, want [g]", got)
	}
}

func TestReviewBindingUpdateRejectsAnotherReceiptUID(t *testing.T) {
	const (
		original    = "11111111-1111-4111-8111-111111111111"
		replacement = "22222222-2222-4222-8222-222222222222"
	)
	var posts, reads int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.Contains(req.URL.Path, "/vpcs/") {
			http.NotFound(w, req)
			return
		}
		if req.Method == http.MethodPost {
			posts++
			w.WriteHeader(http.StatusAccepted)
			if err := json.NewEncoder(w).Encode(map[string]any{"id": "v1", "uid": replacement, "state": "active", "securityGroups": []string{"g2"}}); err != nil {
				t.Error(err)
			}
			return
		}
		reads++
		if err := json.NewEncoder(w).Encode(map[string]any{"id": "v1", "uid": original, "state": "active", "securityGroups": []string{"g"}}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	r := withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, server.URL, time.Minute))
	stateRaw, s := testValue(t, r, bindingValues("v1", "g"))
	planRaw, _ := testValue(t, r, bindingValues("v1", "g2"))
	req := resource.UpdateRequest{
		State: tfsdk.State{Raw: stateRaw, Schema: s.Schema},
		Plan:  tfsdk.Plan{Raw: planRaw, Schema: s.Schema},
	}
	freshPrivate(t, &req.Private, nil)
	if d := recordUID(context.Background(), req.Private, original); d.HasError() {
		t.Fatal(d)
	}
	updated := resource.UpdateResponse{State: req.State}
	freshPrivate(t, &updated.Private, nil)
	if d := recordUID(context.Background(), updated.Private, original); d.HasError() {
		t.Fatal(d)
	}
	r.Update(context.Background(), req, &updated)
	if !updated.Diagnostics.HasError() {
		t.Error("update accepted a receipt for another VPC incarnation")
	}
	if got := heldUID(context.Background(), updated.Private); got != original {
		t.Errorf("held UID = %q, want the original UID", got)
	}
	if posts != 1 || reads != 4 {
		t.Errorf("posts=%d reads=%d, want the four binding checks and one write before receipt refusal", posts, reads)
	}
}

type bindingTimeoutAPI struct {
	t        *testing.T
	replaced bool
	posts    int
	clears   int
}

func (a *bindingTimeoutAPI) client() (*k0rdent.ClientWithResponses, error) {
	return k0rdent.NewClientWithResponses("http://test.invalid", k0rdent.WithHTTPClient(doerFunc(a.roundTrip)))
}

func (a *bindingTimeoutAPI) roundTrip(req *http.Request) (*http.Response, error) {
	const (
		original    = "11111111-1111-4111-8111-111111111111"
		replacement = "22222222-2222-4222-8222-222222222222"
	)
	uid, state := original, "updating"
	if a.replaced {
		uid, state = replacement, "active"
	}
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")
	answer := func(status int, body any) {
		rec.WriteHeader(status)
		if err := json.NewEncoder(rec).Encode(body); err != nil {
			a.t.Error(err)
		}
	}
	switch {
	case strings.Contains(req.URL.Path, "/vpcs/"):
		if a.posts == 0 {
			state = "active" // Only the binding makes it busy.
		}
		if req.Method == http.MethodPost {
			state = "updating"
			a.posts++
			var body struct {
				SecurityGroups []string `json:"securityGroups"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				a.t.Error(err)
			}
			if len(body.SecurityGroups) == 0 {
				a.clears++
			}
			answer(http.StatusAccepted, map[string]any{"id": "v1", "uid": uid, "state": state, "securityGroups": body.SecurityGroups})
			break
		}
		answer(http.StatusOK, map[string]any{"id": "v1", "uid": uid, "state": state, "securityGroups": []string{"g"}})
	case strings.Contains(req.URL.Path, "/security-groups/"):
		answer(http.StatusOK, map[string]any{"id": "default", "ownerKind": "vpc", "ownerId": uid, "state": "active"})
	case strings.HasSuffix(req.URL.Path, "/security-groups"):
		answer(http.StatusOK, map[string]any{"securityGroups": []any{map[string]any{
			"id": "default", "ownerKind": "vpc", "ownerId": uid, "state": "active",
		}}, "totalCount": 1})
	default:
		answer(http.StatusNotFound, map[string]any{"error": map[string]any{"code": 404, "message": "not found"}})
	}
	return rec.Result(), nil
}

func TestBindingCreateTimeoutKeepsCommittedVPCUID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const original = "11111111-1111-4111-8111-111111111111"
		api := &bindingTimeoutAPI{t: t}
		client, err := api.client()
		if err != nil {
			t.Fatal(err)
		}
		r := withMeta(&vpcSecurityGroupsResource{}, &Meta{Client: client, Region: "test", Project: "test",
			Wait: waitConfig{Timeout: 50 * time.Millisecond, Interval: 10 * time.Millisecond}})
		planRaw, s := testValue(t, r, with(bindingValues("v1", "g"), map[string]tftypes.Value{
			"attached": tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, tftypes.UnknownValue),
		}))
		created := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(planRaw.Type(), nil), Schema: s.Schema}}
		freshPrivate(t, &created.Private, nil)
		r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}}, &created)
		t.Logf("create diagnostics: %v", created.Diagnostics.Errors())
		if !created.Diagnostics.HasError() {
			t.Fatal("create succeeded while the committed VPC kept updating")
		}
		if got := heldUID(context.Background(), created.Private); got != original {
			t.Errorf("UID after committing 202 = %q, want original %q", got, original)
		}
		if api.posts != 1 {
			t.Fatalf("binding POSTs = %d, want 1", api.posts)
		}

		api.replaced = true
		refreshed := resource.ReadResponse{State: created.State, Private: created.Private}
		r.Read(context.Background(), resource.ReadRequest{State: created.State, Private: created.Private}, &refreshed)
		if !refreshed.State.Raw.IsNull() {
			t.Error("refresh adopted the replacement VPC instead of rejecting its UID")
		}

		destroyed := resource.DeleteResponse{State: created.State}
		r.Delete(context.Background(), resource.DeleteRequest{State: created.State, Private: refreshed.Private}, &destroyed)
		if api.clears != 0 {
			t.Errorf("destroy sent %d clear writes to the replacement VPC", api.clears)
		}
	})
}

func TestBindingDeleteStopsSettlingWhenTheVPCUIDChanges(t *testing.T) {
	const (
		original    = "11111111-1111-4111-8111-111111111111"
		replacement = "22222222-2222-4222-8222-222222222222"
	)
	backend := &bindingServer{t: t, groups: []string{"g"}, uid: original, withDefault: true, posted: make(chan []string, 2)}
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/vpcs/v1") && len(backend.posted) != 0 {
			reads.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]any{
				"id": "v1", "uid": replacement, "state": "active", "securityGroups": []string{"g"},
			}); err != nil {
				t.Errorf("write replacement VPC: %v", err)
			}
			return
		}
		backend.ServeHTTP(w, req)
	}))
	defer server.Close()
	r := withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, server.URL, time.Minute))
	raw, schema := testValue(t, r, bindingValues("v1", "g"))
	req := resource.DeleteRequest{State: tfsdk.State{Raw: raw, Schema: schema.Schema}}
	freshPrivate(t, &req.Private, nil)
	if d := recordUID(t.Context(), req.Private, original); d.HasError() {
		t.Fatal(d)
	}
	resp := resource.DeleteResponse{State: req.State}
	r.Delete(t.Context(), req, &resp)
	if writes := len(backend.posted); writes != 1 {
		t.Errorf("sent %d detach writes, want one", writes)
	}
	if got := reads.Load(); got != 1 {
		t.Errorf("read the replacement %d times, want one", got)
	}
	if text := diagText(resp.Diagnostics); !resp.Diagnostics.HasError() ||
		!strings.Contains(text, "after its groups were detached") ||
		!strings.Contains(text, "response reports a different VPC UID") {
		t.Errorf("expected a post-detach UID mismatch, got %s", text)
	}
}

func TestBindingFinalReadBeforeDetach(t *testing.T) {
	for _, change := range []string{"groups", "missing ID", "busy"} {
		t.Run(change, func(t *testing.T) {
			var reads, posts atomic.Int32
			server := bindingDetachRace(t, change, &reads, &posts)
			defer server.Close()
			r := withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, server.URL, time.Minute))
			raw, s := testValue(t, r, bindingValues("v1", "mine"))
			resp := resource.DeleteResponse{State: tfsdk.State{Raw: raw, Schema: s.Schema}}
			r.Delete(t.Context(), heldDelete(t, resp.State, identityHeld), &resp)
			if reads.Load() != 3 || posts.Load() != 0 {
				t.Fatalf("%d reads and %d writes", reads.Load(), posts.Load())
			}
			if change == "groups" {
				if resp.Diagnostics.HasError() || !strings.Contains(diagText(resp.Diagnostics), "theirs") {
					t.Fatal(resp.Diagnostics)
				}
			} else if !resp.Diagnostics.HasError() {
				t.Fatal(resp.Diagnostics)
			}
		})
	}
}

func bindingDetachRace(t *testing.T, change string, reads, posts *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			posts.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/security-groups") {
			(&bindingServer{t: t, uid: identityHeld, withDefault: true}).serveGroupList(w)
			return
		}
		row := map[string]any{"id": "v1", "uid": identityHeld, "state": "active", "securityGroups": []string{"mine"}}
		if reads.Add(1) == 3 {
			switch change {
			case "groups":
				row["securityGroups"] = []string{"theirs"}
			case "missing ID":
				delete(row, "id")
			case "busy":
				row["state"] = "updating"
			}
		}
		writeJSON(w, row)
	}))
}

func TestBindingDeleteWhenTheVPCDisappearsAfterDetach(t *testing.T) {
	for _, service := range []bool{true, false} {
		name := "gateway 404"
		if service {
			name = "service 404"
		}
		t.Run(name, func(t *testing.T) {
			backend := &bindingServer{t: t, groups: []string{"g"}, uid: identityHeld, withDefault: true, posted: make(chan []string, 2)}
			polls := 0
			handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/vpcs/v1") && len(backend.posted) != 0 {
					polls++
					if service {
						writeTestError(t, w, http.StatusNotFound, "vpc not found")
					} else {
						http.Error(w, "gateway route not found", http.StatusNotFound)
					}
					return
				}
				backend.ServeHTTP(w, req)
			})
			r := withMeta(&vpcSecurityGroupsResource{}, &Meta{Client: testHandlerClient(t, handler), Region: "test", Project: "test",
				Wait: waitConfig{Timeout: time.Second, Interval: time.Millisecond}})
			raw, schema := testValue(t, r, bindingValues("v1", "g"))
			state := tfsdk.State{Raw: raw, Schema: schema.Schema}
			resp := resource.DeleteResponse{State: state}
			r.Delete(t.Context(), heldDelete(t, state, identityHeld), &resp)
			if len(backend.posted) != 1 || polls != 1 || resp.Diagnostics.HasError() == service {
				t.Fatalf("detach writes=%d, polls=%d, diagnostics=%v", len(backend.posted), polls, resp.Diagnostics)
			}
		})
	}
}

func TestVPCBindingCanFollowAFailedVPCChange(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, finalUID string
		writes         int
	}{
		{"same VPC", identityHeld, 1},
		{"replaced VPC", identityOther, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result, backend, _ := createBindingWithVPCReads(t, func(n int) (string, string) {
				if n == 1 {
					return "updating", identityHeld
				}
				return "failed", tc.finalUID
			})
			if len(backend.posted) != tc.writes || result.HasError() != (tc.writes == 0) {
				t.Fatalf("binding writes = %d, want %d, diagnostics: %v", len(backend.posted), tc.writes, result)
			}
			if tc.writes == 1 && !slices.Equal(backend.holds(), []string{"g1"}) {
				t.Errorf("VPC holds %v, want [g1]", backend.holds())
			}
		})
	}
}

// createBindingWithVPCReads scripts only the observations before the first POST.
func createBindingWithVPCReads(t *testing.T, observe func(int) (state, uid string)) (diag.Diagnostics, *bindingServer, int) {
	t.Helper()
	backend := &bindingServer{
		t: t, uid: identityHeld, groups: []string{"default"}, withDefault: true, posted: make(chan []string, 4),
	}
	var reads int
	handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/vpcs/v1") && len(backend.posted) == 0 {
			reads++
			state, uid := observe(reads)
			writeJSON(w, map[string]any{"id": "v1", "uid": uid, "state": state, "securityGroups": backend.groups})
			return
		}
		backend.ServeHTTP(w, req)
	})
	r := withMeta(&vpcSecurityGroupsResource{}, &Meta{Client: testHandlerClient(t, handler), Region: "test", Project: "test",
		Wait: waitConfig{Timeout: time.Second, Interval: time.Millisecond}})
	result := attachG1(t, r, "v1")
	return result, backend, reads
}

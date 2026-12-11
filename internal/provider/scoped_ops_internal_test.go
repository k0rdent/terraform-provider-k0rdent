package provider

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// An object deleted out of band while an update reads it back is an error
// that names it, never an empty row in state. The update changes only the
// delete timeout, which every kind has.
func TestAnUpdateThatFindsTheObjectGoneSaysSo(t *testing.T) {
	for _, kind := range []string{"network", "subnet", "security group", "VPC peering", "instance group"} {
		t.Run(kind, func(t *testing.T) {
			platform, run := resumableRun(t, kind)
			platform.createState = "active"
			run.config = withOperationTimeout(t, run.config, "create", "30s")
			null := tftypes.NewValue(run.obj, nil)
			created := run.apply(context.Background(), null, run.plan(null, nil))
			if errs := diagnosticErrors(created.diags); len(errs) > 0 {
				t.Fatalf("the create failed: %v", errs)
			}
			run.config = withOperationTimeout(t, run.config, "delete", "1h")
			update := run.plan(created.state, created.private)
			platform.reap()
			got := run.apply(context.Background(), created.state, update)
			containsAll(t, "the update's error", strings.Join(diagnosticErrors(got.diags), "\n"),
				"The "+kind+" disappeared during the update", "after the change answered 404")
		})
	}
}

func TestUpdatesWithoutWriteSendNoWrite(t *testing.T) {
	for _, kind := range []string{"subnet", "VPC peering"} {
		t.Run(kind, func(t *testing.T) {
			platform, run := resumableRun(t, kind)
			platform.createState = "active"
			run.config = withOperationTimeout(t, run.config, "create", "30s")
			null := tftypes.NewValue(run.obj, nil)
			created := run.apply(context.Background(), null, run.plan(null, nil))
			if errs := diagnosticErrors(created.diags); len(errs) > 0 {
				t.Fatalf("the create failed: %v", errs)
			}
			writes := func() int {
				n := 0
				for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
					n += platform.sent(method, "")
				}
				return n
			}

			run.config = withOperationTimeout(t, run.config, "delete", "1h")
			update := run.plan(created.state, created.private)
			before := writes()
			got := run.apply(context.Background(), created.state, update)
			if errs := diagnosticErrors(got.diags); len(errs) > 0 {
				t.Fatalf("the update failed: %v", errs)
			}
			if n := writes() - before; n != 0 {
				t.Errorf("the update sent %d writes, want none", n)
			}
		})
	}
}

func withOperationTimeout(t *testing.T, config tftypes.Value, operation, d string) tftypes.Value {
	t.Helper()
	var attrs, limits map[string]tftypes.Value
	if err := config.As(&attrs); err != nil {
		t.Fatal(err)
	}
	if err := attrs["timeouts"].As(&limits); err != nil {
		t.Fatal(err)
	}
	limits[operation] = tftypes.NewValue(tftypes.String, d)
	attrs["timeouts"] = tftypes.NewValue(attrs["timeouts"].Type(), limits)
	return tftypes.NewValue(config.Type(), attrs)
}

const (
	heldUpdateUID  = "11111111-1111-4111-8111-111111111111"
	otherUpdateUID = "22222222-2222-4222-8222-222222222222"
)

type updateUIDCase struct {
	name, observed string
	wantWrite      bool
	want           []string
}

func updateUIDCases() []updateUIDCase {
	return []updateUIDCase{
		{name: "matching uid", observed: heldUpdateUID, wantWrite: true},
		{name: "another uid", observed: otherUpdateUID,
			want: []string{"changed identity before the update", otherUpdateUID}},
		{name: "no uid", observed: "", want: []string{
			"returned no uid", "can't confirm it's the same object", "`terraform apply -refresh-only`, then retry",
		}},
	}
}

func TestScopedUpdatesCheckTheHeldUID(t *testing.T) {
	for _, kind := range []string{"security group", "instance group", "network", "file store"} {
		for _, tc := range updateUIDCases() {
			t.Run(kind+"/"+tc.name, func(t *testing.T) { checkScopedUpdateUID(t, kind, tc) })
		}
	}
}

func checkScopedUpdateUID(t *testing.T, kind string, tc updateUIDCase) {
	t.Helper()
	platform, run := resumableRun(t, kind)
	platform.createState = "active"
	platform.body["uid"] = heldUpdateUID
	run.config = withOperationTimeout(t, run.config, "create", "30s")
	null := tftypes.NewValue(run.obj, nil)
	created := run.apply(context.Background(), null, run.plan(null, nil))
	if errs := diagnosticErrors(created.diags); len(errs) != 0 {
		t.Fatalf("create: %v", errs)
	}

	var attrs map[string]tftypes.Value
	if err := run.config.As(&attrs); err != nil {
		t.Fatal(err)
	}
	attrs["display_name"] = str("after")
	if kind == "network" {
		attrs["tags"] = tftypes.NewValue(attrs["tags"].Type(), map[string]tftypes.Value{"team": str("after")})
		platform.body["tags"] = map[string]any{createTokenTag(): "held-token"}
	}
	run.config = tftypes.NewValue(run.config.Type(), attrs)
	run.config = withOperationTimeout(t, run.config, "update", "30s")
	update := run.plan(created.state, created.private)
	before := platform.sent(http.MethodPatch, "")
	readsBefore := platform.sent(http.MethodGet, "/"+platform.id)
	readsAtWrite := -1
	platform.answer = func(r *http.Request, body map[string]any) {
		if r.Method == http.MethodGet {
			body["uid"] = tc.observed
			if tc.observed == "" {
				delete(body, "uid")
			}
		}
		if r.Method == http.MethodPatch && readsAtWrite < 0 {
			readsAtWrite = platform.sent(http.MethodGet, "/"+platform.id) - readsBefore
		}
	}
	got := run.apply(context.Background(), created.state, update)
	checkUpdateUIDResult(t, got.diags, platform.sent(http.MethodPatch, "")-before, tc)
	if kind == "network" && tc.wantWrite && readsAtWrite != 1 {
		t.Errorf("tagged update read the network %d times before its write, want once", readsAtWrite)
	}
}

func TestProjectUpdateChecksTheHeldUID(t *testing.T) {
	for _, tc := range updateUIDCases() {
		t.Run(tc.name, func(t *testing.T) { checkProjectUpdateUID(t, tc) })
	}
}

func checkProjectUpdateUID(t *testing.T, tc updateUIDCase) {
	t.Helper()
	api := &projectAPI{get: func(int) (int, map[string]any) {
		body := projectBody("active", "before", "")
		body["uid"] = tc.observed
		if tc.observed == "" {
			delete(body, "uid")
		}
		return http.StatusOK, body
	}}
	server := api.serve(t)
	defer server.Close()
	state := projectState(t, map[string]tftypes.Value{
		"display_name": str("before"), "status": str("active"),
	})
	plan := projectState(t, map[string]tftypes.Value{
		"display_name": str("after"), "status": str("active"),
	})
	req := resource.UpdateRequest{State: state, Plan: tfsdk.Plan(plan)}
	freshPrivate(t, &req.Private, nil)
	if d := recordUID(context.Background(), req.Private, heldUpdateUID); d.HasError() {
		t.Fatal(d)
	}
	resp := resource.UpdateResponse{State: state}
	r := &projectResource{meta: testClusterMeta(t, server.URL, time.Minute)}
	r.Update(context.Background(), req, &resp)
	writes := 0
	if api.patched != nil {
		writes = 1
	}
	checkUpdateUIDResult(t, resp.Diagnostics, writes, tc)
}

func TestVPCBindingUpdateChecksTheHeldUID(t *testing.T) {
	for _, tc := range updateUIDCases() {
		t.Run(tc.name, func(t *testing.T) { checkVPCBindingUpdateUID(t, tc) })
	}
}

func checkVPCBindingUpdateUID(t *testing.T, tc updateUIDCase) {
	t.Helper()
	posts := 0
	platform := &bindingServer{t: t, groups: []string{"g1"}, uid: tc.observed}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts++
		}
		platform.ServeHTTP(w, r)
	}))
	defer server.Close()
	r := &vpcSecurityGroupsResource{meta: testClusterMeta(t, server.URL, time.Minute)}
	raw, s := testValue(t, r, bindingValues("v1", "g1"))
	state := tfsdk.State{Raw: raw, Schema: s.Schema}
	req := resource.UpdateRequest{State: state, Plan: tfsdk.Plan{Raw: raw, Schema: s.Schema}}
	freshPrivate(t, &req.Private, nil)
	if d := recordUID(context.Background(), req.Private, heldUpdateUID); d.HasError() {
		t.Fatal(d)
	}
	resp := resource.UpdateResponse{State: state}
	r.Update(context.Background(), req, &resp)
	checkUpdateUIDResult(t, resp.Diagnostics, posts, tc)
}

func checkUpdateUIDResult(t *testing.T, diags any, writes int, tc updateUIDCase) {
	t.Helper()
	var text string
	switch d := diags.(type) {
	case []*tfprotov6.Diagnostic:
		text = strings.Join(diagnosticErrors(d), "\n")
	case diag.Diagnostics:
		text = diagText(d)
	}
	if tc.wantWrite {
		if text != "" || writes != 1 {
			t.Errorf("writes = %d, diagnostics = %s, want one write and no errors", writes, text)
		}
		return
	}
	if writes != 0 {
		t.Errorf("writes = %d, want none when the preflight refuses", writes)
	}
	containsAll(t, "the update's identity error", text, tc.want...)
}

// A delete the platform refuses with a 409 is reported, and the kind then adds
// what it knows. A security group names what still holds it.
func TestScopedUpdateCommentLimitsCreationResume(t *testing.T) {
	t.Parallel()
	file, err := parser.ParseFile(token.NewFileSet(), "scoped_update.go", nil, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Name.Name == "beginScopedUpdate" {
			if doc := fn.Doc.Text(); !strings.Contains(doc, "resume-only") || !strings.Contains(doc, "interrupted creation") {
				t.Errorf("comment overpromises creation recovery: %q", doc)
			}
			return
		}
	}
	t.Fatal("beginScopedUpdate was not found")
}

func TestARefusedDeleteGetsTheKindsOwnExplanation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/auth/token"):
			writeJSON(w, map[string]any{"access_token": "t", "token_type": "Bearer", "expires_in": 900})
		case strings.HasSuffix(r.URL.Path, "/attachments"):
			writeJSON(w, map[string]any{"attachments": []any{map[string]any{"kind": "cluster", "id": "c1", "state": "active"}}})
		case r.Method == http.MethodDelete:
			writeTestError(t, w, http.StatusConflict, "in use")
		default:
			writeJSON(w, map[string]any{"id": "sg", "state": "active"})
		}
	}))
	defer server.Close()
	r := &securityGroupResource{meta: testClusterMeta(t, server.URL, time.Minute)}
	raw, s := testValue(t, r, map[string]tftypes.Value{"id": str("sg"), "region": str("test"), "project": str("test")})
	state := tfsdk.State{Raw: raw, Schema: s.Schema}
	resp := resource.DeleteResponse{State: state}
	r.Delete(context.Background(), resource.DeleteRequest{State: state}, &resp)

	if !resp.Diagnostics.HasError() {
		t.Fatal("a 409 to the delete was not reported")
	}
	if w := resp.Diagnostics.Warnings(); len(w) != 1 || !strings.Contains(w[0].Detail(), "cluster c1 (active)") {
		t.Errorf("warnings = %v, want the one naming the holder", w)
	}
}

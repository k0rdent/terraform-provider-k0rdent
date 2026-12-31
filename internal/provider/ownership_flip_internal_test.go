package provider

import (
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// flipRun uses a timeout long enough to allow for host load. Tests that depend
// on the timeout expiring use a virtual clock.
func flipRun(t *testing.T, k string, p *slowPlatform) *protocolRun {
	kind := pendingKinds()[k]
	cfg := kind.plan(t, kind.build(&Meta{}))
	cfg[createTokenAttribute] = str("token")
	h := p.handler()
	if k == "cluster" {
		h = (claimAccessCase{}).handler(t, h)
		cfg[onCreateTimeoutAttribute] = str("keep")
	}
	return newProtocolRunWithProvider(t, "http://127.0.0.1", resumableKinds[k], cfg, map[string]string{"create": "30s", "update": "30s", "delete": "30s"}, &protocolHandlerProvider{aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}, handler: h, t: t})
}

func flipCaseAdopt(t *testing.T) {
	for _, mode := range []string{"same", "token", "uid", "id", "404", "403"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			runAdoptFlip(t, mode)
		})
	}
}

func runAdoptFlip(t *testing.T, mode string) {
	p := hardwarePlatform(t, "cluster")
	p.createState = "active"
	r := flipRun(t, "cluster", p)
	null := tftypes.NewValue(r.obj, nil)
	f := r.apply(t.Context(), null, r.plan(null, nil))
	if f.state.IsNull() {
		t.Fatal(f.diags)
	}
	r.config = withValues(t, r.config, map[string]tftypes.Value{adoptOnlyAttribute: tftypes.NewValue(tftypes.Bool, true)})
	n := 0
	p.answer = func(req *http.Request, _ map[string]any) {
		answerAdoptFlip(p, mode, req, &n)
	}
	// The plan reads the cluster before the change. The apply
	// reads it afterwards.
	g := r.apply(t.Context(), null, r.plan(null, nil))
	uid := map[string]tftypes.Value{"same": recoveryValue(t, f.state, "uid"), "uid": str(otherDeleteUID)}[mode]
	switch failed := len(diagnosticErrors(g.diags)) != 0; {
	case mode == "403":
		if !failed || !g.state.IsNull() {
			t.Errorf("a refused read left the row %s: %s", g.state, protoDiagText(g.diags))
		}
		return
	case failed || g.state.IsNull():
		t.Fatalf("the adoption failed: %s", protoDiagText(g.diags))
	case uid.IsNull() != recoveryValue(t, g.state, "uid").IsNull(), !uid.IsNull() && !recoveryValue(t, g.state, "uid").Equal(uid):
		t.Errorf("recorded the UID %s, want %s", recoveryValue(t, g.state, "uid"), uid)
	}
	// The older row doesn't authorize changes to an object this process took
	// over or couldn't identify.
	r.destroy(f.state, f.private)
	if n := p.sent("DELETE", ""); n != 0 {
		t.Errorf("the older row's destroy sent %d deletes", n)
	}
	r.destroy(g.state, g.private)
	want := 0
	if !uid.IsNull() {
		want = 1
	}
	if n := p.sent("DELETE", ""); n != want {
		t.Errorf("the new row's destroy sent %d deletes, want %d", n, want)
	}
}

func flipCaseStale(t *testing.T) {
	for _, k := range []string{"cluster", "security group", "network"} {
		t.Run(k, func(t *testing.T) {
			t.Parallel()
			p, _ := resumableRun(t, k)
			p.createState = "active"
			r := flipRun(t, k, p)
			null := tftypes.NewValue(r.obj, nil)
			f := r.apply(t.Context(), null, r.plan(null, nil))
			if f.state.IsNull() {
				t.Fatal(f.diags)
			}
			r.config = withValues(t, r.config, map[string]tftypes.Value{"description": str("old edit")})
			pl := r.plan(f.state, f.private)
			p.setField("uid", otherDeleteUID)
			before := p.sent("PATCH", "")
			o := r.apply(t.Context(), f.state, pl)
			if n := p.sent("PATCH", "") - before; n != 0 || len(diagnosticErrors(o.diags)) == 0 {
				t.Errorf("stale PATCH=%d", n)
			}
			r.destroy(f.state, f.private)
			if n := p.sent("DELETE", ""); n != 0 {
				t.Errorf("cleanup DELETE=%d", n)
			}
		})
	}
}

func flipCaseNoPrivate(t *testing.T) {
	for _, k := range []string{"cluster", "security group", "network", "file store", "instance group", "subnet", "VPC peering"} {
		t.Run(k, func(t *testing.T) {
			t.Parallel()
			p, r := resumableRunWithTimeouts(t, k, nil)
			f := interruptedCreate(r, p)
			if f.state.IsNull() {
				t.Fatal(f.diags)
			}
			p.settle()
			p.setField("uid", otherDeleteUID)
			p.setField("tags", map[string]any{})
			p.setAnswer(func(req *http.Request, _ map[string]any) {
				if req.Method == "DELETE" {
					p.reap()
				}
			})
			r.destroy(f.state, nil)
			if n := p.sent("DELETE", ""); n != 0 {
				t.Errorf("DELETE=%d without private state", n)
			}
		})
	}
}

func flipCaseFinalClaim(t *testing.T) {
	for _, k := range []string{"security group", "network"} {
		for _, mode := range []string{"deleting", "failed", "updating"} {
			t.Run(k+"/"+mode, func(t *testing.T) {
				t.Parallel()
				runFinalClaimFlip(t, k, mode)
			})
		}
	}
}

func runFinalClaimFlip(t *testing.T, k, mode string) {
	p, _ := resumableRun(t, k)
	p.createState = "active"
	r := flipRun(t, k, p)
	null := tftypes.NewValue(r.obj, nil)
	f := r.apply(t.Context(), null, r.plan(null, nil))
	if f.state.IsNull() {
		t.Fatal(f.diags)
	}
	pl := r.plan(null, nil)
	n := 0
	p.answer = func(req *http.Request, b map[string]any) {
		if req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/"+p.id) {
			n++
			if n >= 3 {
				b["state"] = mode
			}
		}
	}
	g := r.apply(t.Context(), null, pl)
	if n := p.sent("PATCH", ""); n != 0 || len(diagnosticErrors(g.diags)) == 0 {
		t.Errorf("unready claim PATCH=%d", n)
	}
}

func flipCaseClaimRace(t *testing.T) {
	for _, mode := range []string{"failed", "deleting", "updating", "lateGroups", "stealToken", "postFailure"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			// After postFailure's write the cluster never settles, so only the
			// limit ends its wait.
			synctest.Test(t, func(t *testing.T) { runClaimRaceFlip(t, mode) })
		})
	}
}

func runClaimRaceFlip(t *testing.T, mode string) {
	p := hardwarePlatform(t, "cluster")
	p.createState = "active"
	r := flipRun(t, "cluster", p)
	null := tftypes.NewValue(r.obj, nil)
	f := r.apply(t.Context(), null, r.plan(null, nil))
	if f.state.IsNull() {
		t.Fatal(f.diags)
	}
	p.setField("displayName", "before the takeover")
	r.config = withValues(t, r.config, map[string]tftypes.Value{nameDisplayName: str("the takeover's")})
	if mode != "lateGroups" {
		r.config = withValues(t, r.config, map[string]tftypes.Value{onCreateTimeoutAttribute: str("taint")})
	}
	pl := r.plan(null, nil)
	n := 0
	p.answer = func(req *http.Request, b map[string]any) {
		answerClaimRaceFlip(p, mode, req, b, &n)
	}
	g := r.apply(t.Context(), null, pl)
	if mode == "failed" {
		if p.sent("PATCH", "") != 0 || len(diagnosticErrors(g.diags)) == 0 || !g.state.IsNull() {
			t.Errorf("want an error, no row and no change sent: %s", protoDiagText(g.diags))
		}
		return
	}
	written := mode == "lateGroups" || mode == "postFailure"
	want := 0
	if written {
		want = 1
	}
	if p.sent("PATCH", "") != want || len(diagnosticErrors(g.diags)) == 0 || !g.state.IsNull() {
		t.Errorf("PATCH=%d null=%v: %s", p.sent("PATCH", ""), g.state.IsNull(), protoDiagText(g.diags))
	}
	if !written {
		checkNullAdvice(t, protoDiagText(g.diags))
	}
}

func flipCaseProven(t *testing.T) {
	for _, mode := range []string{"pollUID", "pollNoUID", "pollToken", "final404", "short403", "plain404", "shortSparse404", "finalUID", "poll403"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			runProvenFlip(t, mode)
		})
	}
}

func runProvenFlip(t *testing.T, mode string) {
	p := hardwarePlatform(t, "cluster")
	p.createState = "active"
	r := flipRun(t, "cluster", p)
	null := tftypes.NewValue(r.obj, nil)
	if mode == "plain404" || mode == "shortSparse404" {
		r.config = withValues(t, r.config, map[string]tftypes.Value{createTokenAttribute: tftypes.NewValue(tftypes.String, nil)})
	}
	pl := r.plan(null, nil)
	n := 0
	p.answer = func(req *http.Request, b map[string]any) {
		answerProvenFlip(p, mode, req, b, &n)
	}
	g := r.apply(t.Context(), null, pl)
	checkProvenFlip(t, mode, g)
}

func flipCaseSecond(t *testing.T) {
	for _, k := range []string{"security group", "network", "file store", "instance group"} {
		t.Run(k, func(t *testing.T) {
			t.Parallel()
			runSecondFlip(t, k)
		})
	}
}

func runSecondFlip(t *testing.T, k string) {
	p, r := resumableRunWithTimeouts(t, k, nil)
	f := interruptedCreate(r, p)
	s, pr := r.read(f.state, f.private)
	r.config = withValues(t, r.config, map[string]tftypes.Value{"description": str("wanted")})
	pl := r.plan(s, pr)
	p.settle()
	n := 0
	p.setAnswer(func(req *http.Request, b map[string]any) {
		if req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/"+p.id) {
			n++
			if n >= 3 {
				b["state"] = "deleting"
			}
		}
	})
	g := r.apply(t.Context(), s, pl)
	if !r3Marker(t, g.private) || !strings.Contains(protoDiagText(g.diags), "404") {
		t.Error("lost recovery evidence or 404 advice")
	}
	s2, pr2 := r.read(g.state, g.private)
	pl2, errs := r.tryPlan(s2, pr2)
	if len(errs) != 0 {
		if p.sent("PATCH", "") != 0 || !strings.Contains(fmt.Sprint(errs), "404") {
			t.Errorf("unsafe replan: %v", errs)
		}
		return
	}
	h := r.apply(t.Context(), s2, pl2)
	if p.sent("PATCH", "") != 0 || len(diagnosticErrors(h.diags)) == 0 {
		t.Errorf("teardown PATCH=%d", p.sent("PATCH", ""))
	}
}

func flipCaseHeldDelete(t *testing.T) {
	for _, kind := range namedKinds()[:2] {
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			r, p, state := heldNamedRow(t, kind, func(body map[string]any) { body["uid"] = namedOtherUID })
			resp := resource.DeleteResponse{State: state}
			r.Delete(t.Context(), heldDelete(t, state, namedOurUID), &resp)
			if deletes, writes := p.sends(); p.reads < 2 || deletes != 0 || writes != 0 {
				t.Errorf("reads=%d DELETE=%d writes=%d", p.reads, deletes, writes)
			}
		})
	}
}

func flipProjectUpdate(t *testing.T, field string) {
	r, p, state := heldNamedRow(t, namedKinds()[0], func(body map[string]any) {
		body[field] = map[string]any{"uid": namedOtherUID, "organizationId": "another", "status": "deleting"}[field]
	})
	resp := updateNamed(t, r, state, namedOurUID)
	if _, n := p.sends(); p.reads < 2 || n != 0 || !resp.Diagnostics.HasError() {
		t.Errorf("%s flip after %d reads PATCH=%d", field, p.reads, n)
	}
}

func flipCaseResend(t *testing.T) {
	for _, k := range []string{"security group", "network", "instance group", "file store"} {
		for _, status := range []int{409, 429} {
			if status == 409 && k != "security group" {
				continue
			}
			t.Run(k+http.StatusText(status), func(t *testing.T) {
				t.Parallel()
				runResendFlip(t, k, status)
			})
		}
	}
}

func runResendFlip(t *testing.T, k string, status int) {
	p, _ := resumableRun(t, k)
	kind := pendingKinds()[k]
	cfg := kind.plan(t, kind.build(&Meta{}))
	calls := 0
	n := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == "PATCH" {
			calls++
			if calls == 1 {
				p.body["uid"] = otherDeleteUID
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(status)
				writeFlipBusy(t, w, status)
				return
			}
		}
		if req.Method == "GET" && calls == 1 && strings.HasSuffix(req.URL.Path, "/"+p.id) {
			n++
		}
		p.handler().ServeHTTP(w, req)
	}))
	defer server.Close()
	r := newProtocolRun(t, server.URL, resumableKinds[k], cfg, map[string]string{"update": "30s"})
	f := interruptedCreate(r, p)
	s, pr := r.read(f.state, f.private)
	r.config = withValues(t, r.config, map[string]tftypes.Value{"description": str("wanted")})
	pl := r.plan(s, pr)
	p.settle()
	g := r.apply(t.Context(), s, pl)
	if calls != 1 || n == 0 || len(diagnosticErrors(g.diags)) == 0 {
		t.Errorf("PATCH=%d reads between=%d", calls, n)
	}
}

func flipCaseClaimMoreWrites(t *testing.T) {
	for _, mode := range []string{"token", "access", "scope", "del"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			runClaimMoreWritesFlip(t, mode)
		})
	}
}

func runClaimMoreWritesFlip(t *testing.T, mode string) {
	p := hardwarePlatform(t, "cluster")
	p.settle()
	p.body["tags"] = map[string]any{createTokenTag(): "token"}
	r := flipRun(t, "cluster", p)
	null := tftypes.NewValue(r.obj, nil)
	r.config = withValues(t, r.config, map[string]tftypes.Value{"security_groups": tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, []tftypes.Value{str("sg1")})})
	pl := r.plan(null, nil)
	p.answer = func(req *http.Request, b map[string]any) {
		answerClaimMoreWritesFlip(p, mode, req, b)
	}
	g := r.apply(t.Context(), null, pl)
	want := 1
	if mode == "scope" {
		want = 0
	}
	if p.sent("PATCH", "") != want || len(diagnosticErrors(g.diags)) == 0 || !g.state.IsNull() {
		t.Errorf("PATCH=%d null=%v", p.sent("PATCH", ""), g.state.IsNull())
	}
}

func flipCaseMissingPrivateRefresh(t *testing.T) {
	for _, k := range []string{"cluster", "network", "security group"} {
		t.Run(k, func(t *testing.T) {
			t.Parallel()
			runMissingPrivateRefreshFlip(t, k)
		})
	}
}

func runMissingPrivateRefreshFlip(t *testing.T, k string) {
	p, _ := resumableRun(t, k)
	p.createState = "active"
	r := flipRun(t, k, p)
	null := tftypes.NewValue(r.obj, nil)
	if k == "cluster" {
		r.config = withValues(t, r.config, map[string]tftypes.Value{createTokenAttribute: tftypes.NewValue(tftypes.String, nil)})
	}
	f := r.apply(t.Context(), null, r.plan(null, nil))
	if f.state.IsNull() {
		t.Fatal(f.diags)
	}
	p.setField("uid", otherDeleteUID)
	if k == "cluster" {
		p.setField("tags", map[string]any{})
	}
	s, pr := r.read(f.state, nil)
	p.answer = func(req *http.Request, _ map[string]any) {
		if req.Method == "DELETE" {
			p.reap()
		}
	}
	if !s.IsNull() {
		r.destroy(s, pr)
	}
	if n := p.sent("DELETE", ""); n != 0 {
		t.Errorf("refresh then DELETE=%d", n)
	}
}

func flipCaseNewUIDAfterWrite(t *testing.T) {
	for _, k := range []string{"security group", "network", "instance group", "file store"} {
		t.Run(k, func(t *testing.T) {
			t.Parallel()
			p, r := resumableRunWithTimeouts(t, k, nil)
			f := interruptedCreate(r, p)
			s, pr := r.read(f.state, f.private)
			r.config = withValues(t, r.config, map[string]tftypes.Value{"description": str("wanted")})
			pl := r.plan(s, pr)
			p.settle()
			p.setAnswer(func(req *http.Request, b map[string]any) {
				if req.Method == "GET" && p.sent("PATCH", "") > 0 {
					b["uid"] = otherDeleteUID
					b["description"] = "from-replacement"
				}
			})
			g := r.apply(t.Context(), s, pl)
			if len(diagnosticErrors(g.diags)) == 0 || recoveryValue(t, g.state, "description").Equal(str("from-replacement")) {
				t.Errorf("accepted replacement after %d PATCHes", p.sent("PATCH", ""))
			}
		})
	}
}

func checkProvenFlip(t *testing.T, mode string, g applied) {
	text := protoDiagText(g.diags)
	switch mode {
	case "pollNoUID", "poll403":
		if g.state.IsNull() || !r3Marker(t, g.private) || stateOf(t, g.state) == "active" {
			t.Errorf("lost verified UID or reported readiness: %s", text)
		}
	case "finalUID":
		// Another UID in the final readback is the identity error even
		// under `keep`. With the durable token, the row is cleared for the
		// next apply to claim the cluster by it.
		if !g.state.IsNull() || len(diagnosticErrors(g.diags)) != 1 ||
			!strings.Contains(text, "readback returned UID") || !strings.Contains(text, "state records no cluster") {
			t.Errorf("want the identity error with the row cleared: %s", text)
		}
	case "short403":
		if strings.Contains(text, "before sending a create found it") {
			t.Error("invented a lookup before POST")
		}
	case "pollToken":
		if g.state.IsNull() || len(diagnosticErrors(g.diags)) != 0 || stateOf(t, g.state) != settledState {
			t.Errorf("the create's own cluster was given up with its tags: %s", text)
		}
	default:
		if !g.state.IsNull() || len(diagnosticErrors(g.diags)) == 0 {
			t.Error("unverified create")
		}
	}
}

func checkNullAdvice(t *testing.T, text string) {
	for _, bad := range []string{"terraform destroy", "terraform untaint", "Terraform taints"} {
		if strings.Contains(text, bad) {
			t.Errorf("unsafe null-row advice: %s", text)
		}
	}
}

func TestOwnershipFlip(t *testing.T) {
	t.Parallel()
	cases := map[string]func(*testing.T){"Adopt": flipCaseAdopt, "Stale": flipCaseStale, "NoPrivate": flipCaseNoPrivate, "FinalClaim": flipCaseFinalClaim, "ClaimRace": flipCaseClaimRace, "Proven": flipCaseProven, "Second": flipCaseSecond, "HeldDelete": flipCaseHeldDelete, "Resend": flipCaseResend, "ClaimMoreWrites": flipCaseClaimMoreWrites, "MissingPrivateRefresh": flipCaseMissingPrivateRefresh, "NewUIDAfterWrite": flipCaseNewUIDAfterWrite}
	for _, seed := range []int64{61, 607, 6007} {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewSource(seed))
			bindingAt := 1 + rand.New(rand.NewSource(seed)).Intn(2)
			t.Run("binding", func(t *testing.T) {
				t.Parallel()
				flipBinding(t, bindingAt)
			})
			subscriptionUID := []string{otherDeleteUID, namedOtherUID}[rand.New(rand.NewSource(seed)).Intn(2)]
			t.Run("subscription", func(t *testing.T) {
				t.Parallel()
				flipSubscription(t, subscriptionUID)
			})
			projectField := []string{"uid", "organizationId", "status"}[rand.New(rand.NewSource(seed)).Intn(3)]
			t.Run("project", func(t *testing.T) {
				t.Parallel()
				flipProjectUpdate(t, projectField)
			})
			for _, k := range []string{"cluster", "security group", "network"} {
				claimRand := rand.New(rand.NewSource(seed))
				field, at := unboundFields[claimRand.Intn(len(unboundFields))], 2+claimRand.Intn(6)
				t.Run(k+"/claim", func(t *testing.T) {
					t.Parallel()
					flipClaim(t, k, field, at)
				})
			}
			for _, kind := range []string{"cluster", "security group", "network", "file store", "instance group", "subnet", "VPC peering"} {
				for _, path := range []string{"create", "update", "destroy", "resend"} {
					sub := rand.New(rand.NewSource(rng.Int63()))
					fields := boundFields // A create answer names the UID, so only a resend looks at the token.
					if path == "resend" {
						fields = unboundFields
					}
					field, at := fields[sub.Intn(len(fields))], 1+sub.Intn(2)
					t.Run(kind+"/"+path, func(t *testing.T) {
						t.Parallel()
						runFlip(t, kind, path, field, at)
					})
				}
			}
		})
	}
	// Fixed boundary cases complement the randomized read positions.
	for name, run := range cases {
		t.Run("seed=61/"+name, func(t *testing.T) {
			t.Parallel()
			run(t)
		})
	}
}

// The provider matches a row to its object by UID, ID, and scope. It also
// checks the create token until the row has a UID.
var (
	boundFields   = []string{"uid", "id", "scope", "lifecycle"}
	unboundFields = append([]string{"token"}, boundFields...)
)

// The platform changes on a read and stays changed. Count attempts at the
// handler boundary, including a request the handler itself would refuse.
type flipSchedule struct {
	field             string
	at                int
	reads, bad, posts atomic.Int64
	changed, armed    atomic.Bool
	// ends completes the pending delete after two more reads. Without it,
	// destroy would wait for deletion until the timeout.
	ends bool
}

func (s *flipSchedule) observe(p *slowPlatform, req *http.Request, b map[string]any) {
	if !s.armed.Load() {
		return
	}
	if req.Method == "DELETE" {
		p.reap()
	}
	if req.Method != "GET" || !strings.HasSuffix(req.URL.Path, "/"+p.id) {
		return
	}
	if s.reads.Add(1) < int64(s.at) {
		return
	}
	s.changed.Store(true)
	switch s.field {
	case "uid":
		b["uid"] = otherDeleteUID
	case "id":
		b["id"] = "replacement"
	case "scope":
		b["selfLink"] = "/v1/regions/other/projects/elsewhere/compute/clusters/" + p.id
	case "token":
		b["tags"] = map[string]any{createTokenTag(): "changed"}
	case "lifecycle":
		b["state"] = "deleting"
		if s.ends && s.reads.Load() >= int64(s.at)+2 {
			p.reap()
		}
	}
}

func (s *flipSchedule) serve(p *slowPlatform, path string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == "POST" && !strings.HasSuffix(req.URL.Path, "/auth/token") {
			if posts := s.posts.Add(1); path == "resend" && posts == 1 {
				p.settle()
				w.Header().Set("Retry-After", "0")
				writeTestError(p.t, w, 429, "deferred")
				return
			}
		}
		if s.changed.Load() && (req.Method == "DELETE" || req.Method == "PATCH") {
			s.bad.Add(1)
		}
		p.handler().ServeHTTP(w, req)
	})
}

func runFlip(t *testing.T, k, path, field string, at int) {
	if path == "update" && (k == "subnet" || k == "VPC peering") {
		return
	}
	p, _ := resumableRun(t, k)
	p.createState = "active"
	s := &flipSchedule{field: field, at: at, ends: path == "destroy"}
	p.setAnswer(func(req *http.Request, b map[string]any) { s.observe(p, req, b) })
	server := httptest.NewServer(s.serve(p, path))
	defer server.Close()
	kind := pendingKinds()[k]
	cfg := kind.plan(t, kind.build(&Meta{}))
	r := newProtocolRun(t, server.URL, resumableKinds[k], cfg, map[string]string{"create": "30s", "update": "30s", "delete": "30s"})
	null := tftypes.NewValue(r.obj, nil)
	pl := r.plan(null, nil)
	s.armed.Store(path == "create" || path == "resend")
	a := r.apply(t.Context(), null, pl)
	if path == "resend" {
		server.Close()
		if s.posts.Load() != 1 || len(diagnosticErrors(a.diags)) == 0 {
			t.Errorf("POST=%d, accepted unowned object", s.posts.Load())
		}
		return
	}
	if path != "create" {
		if a.state.IsNull() || len(diagnosticErrors(a.diags)) != 0 {
			t.Fatal(protoDiagText(a.diags))
		}
		a = flipExisting(t, r, s, path, a)
	}
	// A timed-out request can still be in the handler. Count it before checking the result.
	server.Close()
	if s.bad.Load() != 0 || s.changed.Load() && path != "destroy" && len(diagnosticErrors(a.diags)) == 0 {
		t.Errorf("%s at read %d: %d unowned writes, PATCH=%d DELETE=%d: %s", s.field, s.at, s.bad.Load(), p.sent("PATCH", ""), p.sent("DELETE", ""), protoDiagText(a.diags))
	}
}

func flipExisting(t *testing.T, r *protocolRun, s *flipSchedule, path string, a applied) applied {
	if path == "destroy" {
		state, private := r.read(a.state, a.private)
		s.armed.Store(true)
		return r.destroy(state, private)
	}
	r.config = withValues(t, r.config, map[string]tftypes.Value{"description": str("edited")})
	plan := r.plan(a.state, a.private)
	s.armed.Store(true)
	return r.apply(t.Context(), a.state, plan)
}

func flipSubscription(t *testing.T, other string) {
	writes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != "GET" {
			writes++
			writeTestError(t, w, 409, "conflict")
			return
		}
		writeJSON(w, map[string]any{"subscriptions": []any{map[string]any{"id": other, "url": "https://hooks.example.test/x", "event_types": []string{}}}})
	}))
	defer server.Close()
	r := withMeta(&webhookSubscriptionResource{}, testClusterMeta(t, server.URL, time.Second))
	update := rotateSubscription(t, r)
	raw, s := testValue(t, r, map[string]tftypes.Value{"id": str(testSubscriptionID)})
	st := tfsdk.State{Raw: raw, Schema: s.Schema}
	resp := resource.DeleteResponse{State: st}
	r.Delete(t.Context(), resource.DeleteRequest{State: st}, &resp)
	if writes != 0 || !update.Diagnostics.HasError() {
		t.Errorf("subscription sent %d writes to missing UUID", writes)
	}
}

func flipBinding(t *testing.T, at int) {
	k := pendingKinds()["VPC security group binding"]
	p := &slowPlatform{t: t, id: "v1", body: k.body, createState: "active"}
	p.settle()
	r := newProtocolRun(t, p.serve().URL, vpcSecurityGroupsResourceSuffix, k.plan(t, k.build(&Meta{})), map[string]string{"create": "30s", "update": "30s"})
	state, private := createSettledBinding(t, p, r)
	state, private = r.read(state, private)
	r.config = withValues(t, r.config, map[string]tftypes.Value{"security_groups": tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, []tftypes.Value{str("g2")})})
	pl := r.plan(state, private)
	n := p.sent("POST", "")
	reads := 0
	p.answer = func(req *http.Request, b map[string]any) {
		if req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/v1") {
			reads++
			if reads >= at {
				b["uid"] = otherDeleteUID
			}
		}
	}
	update := r.apply(t.Context(), state, pl)
	r.destroy(state, private)
	if sent := p.sent("POST", "") - n; sent != 0 || len(diagnosticErrors(update.diags)) == 0 {
		t.Errorf("binding POST=%d after read %d", sent, at)
	}
}

func flipClaim(t *testing.T, k, field string, at int) {
	p, _ := resumableRun(t, k)
	p.createState = "active"
	r := flipRun(t, k, p)
	null := tftypes.NewValue(r.obj, nil)
	f := r.apply(t.Context(), null, r.plan(null, nil))
	if f.state.IsNull() || len(diagnosticErrors(f.diags)) > 0 {
		t.Fatal(f.diags)
	}
	pl := r.plan(null, nil)
	s := &flipSchedule{field: field, at: at}
	s.armed.Store(true)
	p.setAnswer(func(req *http.Request, b map[string]any) {
		if s.changed.Load() && (req.Method == "PATCH" || req.Method == "DELETE") {
			s.bad.Add(1)
		}
		s.observe(p, req, b)
	})
	g := r.apply(t.Context(), null, pl)
	if s.changed.Load() && (s.bad.Load() > 0 || len(diagnosticErrors(g.diags)) == 0) {
		t.Errorf("accepted changed %s on read %d, PATCH=%d", s.field, s.at, p.sent("PATCH", ""))
	}
}

func answerAdoptFlip(p *slowPlatform, mode string, req *http.Request, n *int) {
	if req.Method == "DELETE" {
		p.reap()
	}
	if req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/c1") {
		*n++
		if *n == 1 {
			switch mode {
			case "token":
				p.body["tags"] = map[string]any{createTokenTag(): "other"}
			case "uid":
				p.body["uid"] = otherDeleteUID
			case "id":
				p.body["id"] = "other"
			case "404":
				p.reap()
			case "403":
				p.refuseRead()
			}
		}
	}
}

func answerProvenFlip(p *slowPlatform, mode string, req *http.Request, b map[string]any, n *int) {
	adjustProvenPost(p, mode, req, b)
	if req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/c1") && b["state"] == "active" {
		*n++
		if *n == 1 {
			switch mode {
			case "pollUID":
				b["uid"] = otherDeleteUID
			case "pollNoUID":
				delete(b, "uid")
			case "pollToken":
				delete(b, "tags")
			case "plain404", "final404":
				p.reap()
			}
		}
		if *n == 2 {
			if mode == "shortSparse404" {
				p.reap()
			}
			if mode == "finalUID" {
				b["uid"] = otherDeleteUID
			}
		}
	}
}

func answerClaimRaceFlip(p *slowPlatform, mode string, req *http.Request, b map[string]any, n *int) {
	if req.Method != "GET" || !strings.HasSuffix(req.URL.Path, "/c1") {
		return
	}
	*n++
	if *n < 4 {
		return
	}
	switch mode {
	case "failed", "deleting", "updating":
		b["state"] = mode
		b["stateReason"] = "CANCELLED"
	case "lateGroups":
		if p.sent("PATCH", "") > 0 {
			b["securityGroups"] = []any{"extra"}
		}
	case "stealToken":
		if *n == 4 {
			p.body["tags"] = map[string]any{createTokenTag(): "changed"}
			b["tags"] = p.body["tags"]
		}
	case "postFailure":
		if p.sent("PATCH", "") > 0 {
			b["state"] = "updating"
		}
	}
}

func answerClaimMoreWritesFlip(p *slowPlatform, mode string, req *http.Request, b map[string]any) {
	if req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/c1") {
		if mode == "scope" {
			b["projectId"] = "different"
			b["region"] = "other"
			b["selfLink"] = "/v1/regions/other/projects/different/compute/clusters/c1"
		}
		if p.sent("PATCH", "") >= 1 {
			switch mode {
			case "token":
				b["tags"] = map[string]any{createTokenTag(): "different"}
			case "access":
				b["storage"] = map[string]any{"ceilingGiB": 500}
			case "del":
				b["state"] = "deleting"
			}
		}
		if p.sent("PATCH", "") >= 2 {
			b["securityGroups"] = []any{"sg1"}
		}
	}
}

func writeFlipBusy(t *testing.T, w http.ResponseWriter, status int) {
	if status == 409 {
		if _, writeErr := w.Write([]byte(`{"error":{"code":409,"status":"CONFLICT","message":"busy","details":[{"reason":"CONFLICT_IN_USE"}]}}`)); writeErr != nil {
			t.Errorf("write response: %v", writeErr)
		}
	} else {
		if _, writeErr := w.Write([]byte(`{"error":{"code":429,"message":"busy"}}`)); writeErr != nil {
			t.Errorf("write response: %v", writeErr)
		}
	}
}

func adjustProvenPost(p *slowPlatform, mode string, req *http.Request, b map[string]any) {
	if req.Method == "POST" {
		if mode == "short403" {
			delete(b, "tags")
		}
		if mode == "shortSparse404" {
			delete(b, "uid")
		}
		if mode == "short403" || mode == "poll403" {
			p.refuseRead()
		}
	}
}

// Exercise the same change on both sides of the transport boundary. The
// first write receives a refusal. Every subsequent read shows a new owner.
func TestOwnershipFlipRetry(t *testing.T) {
	t.Parallel()
	for _, seed := range []int64{61, 607, 6007} {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewSource(seed))
			for _, kind := range []string{"cluster", "security group", "network", "file store", "instance group", "subnet", "VPC peering"} {
				for _, verb := range []string{"DELETE", "PATCH"} {
					if verb == "PATCH" && (kind == "subnet" || kind == "VPC peering") {
						continue
					}
					field := boundFields[rng.Intn(len(boundFields))]
					t.Run(kind+"/"+verb+"/"+field, func(t *testing.T) {
						t.Parallel()
						retryAfterFlip(t, kind, verb, field, 429)
					})
				}
			}
		})
	}
}

func retryAfterFlip(t *testing.T, kind, verb, field string, status int) {
	p, _ := resumableRun(t, kind)
	p.createState = "active"
	schedule := &flipSchedule{field: field, at: 1, ends: verb == "DELETE"}
	// A timed-out request can leave its handler running after the operation returns.
	var mu sync.Mutex
	p.answer = func(req *http.Request, b map[string]any) {
		mu.Lock()
		defer mu.Unlock()
		schedule.observe(p, req, b)
	}
	writes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == verb {
			mu.Lock()
			writes++
			schedule.armed.Store(true)
			mu.Unlock()
			w.Header().Set("Retry-After", "0")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			writeFlipBusy(t, w, status)
			return
		}
		p.handler().ServeHTTP(w, req)
	}))
	t.Cleanup(server.Close)
	k := pendingKinds()[kind]
	cfg := k.plan(t, k.build(&Meta{}))
	r := newProtocolRun(t, server.URL, resumableKinds[kind], cfg, map[string]string{"create": "30s", "update": "30s", "delete": "30s"})
	null := tftypes.NewValue(r.obj, nil)
	created := r.apply(t.Context(), null, r.plan(null, nil))
	if created.state.IsNull() || len(diagnosticErrors(created.diags)) > 0 {
		t.Fatal(protoDiagText(created.diags))
	}
	state, private := r.read(created.state, created.private)
	if verb == "DELETE" {
		r.destroy(state, private)
	} else {
		r.config = withValues(t, r.config, map[string]tftypes.Value{"description": str("edited")})
		result := r.apply(t.Context(), state, r.plan(state, private))
		if len(diagnosticErrors(result.diags)) == 0 {
			t.Error("reported success after rejection")
		}
	}
	server.Close()
	if writes != 1 || !schedule.changed.Load() {
		t.Errorf("%s=%d, changed=%t, reads after refusal=%d", verb, writes, schedule.changed.Load(), schedule.reads.Load())
	}
}

func TestOwnershipFlipTransfer(t *testing.T) {
	t.Parallel()
	for _, seed := range []int64{61, 607, 6007} {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewSource(seed))
			field := func() string { return boundFields[rng.Intn(len(boundFields))] }
			conflict := field()
			t.Run("busy/"+conflict, func(t *testing.T) {
				t.Parallel()
				retryAfterFlip(t, "security group", "PATCH", conflict, 409)
			})
			for _, k := range []string{"cluster", "security group", "network"} {
				f := field()
				t.Run(k+"/cleanup/"+f, func(t *testing.T) {
					t.Parallel()
					synctest.Test(t, func(t *testing.T) { flipPrior(t, k, f, false) })
				})
			}
			f := boundFields[rng.Intn(3)] // Adoption can proceed during deletion.
			t.Run("cluster/adopt/"+f, func(t *testing.T) {
				t.Parallel()
				flipPrior(t, "cluster", f, true)
			})
		})
	}
}

func flipPrior(t *testing.T, k, field string, adopt bool) {
	p, _ := resumablePlatform(t, k)
	p.createState = "active"
	r := flipRun(t, k, p)
	null := tftypes.NewValue(r.obj, nil)
	a := r.apply(t.Context(), null, r.plan(null, nil))
	if a.state.IsNull() || len(diagnosticErrors(a.diags)) != 0 {
		t.Fatal(protoDiagText(a.diags))
	}
	if adopt {
		r.config = withValues(t, r.config, map[string]tftypes.Value{adoptOnlyAttribute: tftypes.NewValue(tftypes.Bool, true)})
	} else {
		next := flipRun(t, k, p)
		b := next.apply(t.Context(), null, next.plan(null, nil))
		if b.state.IsNull() || len(diagnosticErrors(b.diags)) != 0 {
			t.Fatal(protoDiagText(b.diags))
		}
	}
	s := &flipSchedule{at: 1, field: field}
	s.armed.Store(!adopt)
	before := p.sent("PATCH", "")
	p.setAnswer(func(req *http.Request, b map[string]any) { s.observe(p, req, b) })
	if adopt {
		plan := r.plan(a.state, a.private)
		s.armed.Store(true)
		result := r.apply(t.Context(), a.state, plan)
		if len(diagnosticErrors(result.diags)) == 0 {
			t.Error("adopted a changed owner")
		}
	} else {
		r.destroy(a.state, a.private)
	}
	if n, d := p.sent("PATCH", "")-before, p.sent("DELETE", ""); n != 0 || d != 0 || !s.changed.Load() {
		t.Errorf("changed=%t PATCH=%d DELETE=%d", s.changed.Load(), n, d)
	}
}

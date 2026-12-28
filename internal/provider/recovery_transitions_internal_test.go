package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestNamedTimeoutRequiresContinuousIdentity(t *testing.T) {
	for _, scenario := range []string{"403", "missingID", "wrongID", "tagBefore", "uidAfter", "all404"} {
		t.Run(scenario, func(t *testing.T) {
			namedTimeoutCase(t, scenario)
		})
	}
}

func writeNamedTimeout(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	if _, err := w.Write([]byte(`{"error":{"code":504,"message":"timed out","details":[{"metadata":{"clusterId":"c1"}}]}}`)); err != nil {
		t.Error(err)
	}
}
func editNamedLookup(t *testing.T, p *slowPlatform, w http.ResponseWriter, n int, scenario string) bool {
	switch scenario {
	case "403":
		writeTestError(t, w, 403, "failed")
		return true
	case "missingID":
		delete(p.body, "id")
	case "wrongID":
		p.body["id"] = "wrong"
	case "tagBefore":
		p.body["tags"] = map[string]string{createTokenTag(): "different"}
	case "tagAfter":
		if n > 2 {
			p.body["tags"] = map[string]string{createTokenTag(): "different"}
		}
	case "uidAfter":
		if n > 2 {
			p.body["uid"] = otherDeleteUID
		}
	}
	return false
}

func namedTimeoutHandler(t *testing.T, p *slowPlatform, scenario string, cancel context.CancelFunc) http.Handler {
	posted := false
	respondToLookup := namedLookupResponder(t, p, scenario, cancel)
	handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == "POST" {
			posted = true
			tags := postedTags(t, req)
			p.body["tags"] = tags
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(504)
			writeNamedTimeout(t, w)
			return
		}
		if posted && strings.HasSuffix(req.URL.Path, "/c1") && respondToLookup(w) {
			return
		}
		p.handler().ServeHTTP(w, req)
	})
	return handler
}

func namedLookupResponder(t *testing.T, p *slowPlatform, scenario string, cancel context.CancelFunc) func(http.ResponseWriter) bool {
	n := 0
	return func(w http.ResponseWriter) bool {
		n++
		t.Helper()
		if n == 1 || scenario == "all404" {
			if n == 2 && scenario == "all404" {
				cancel()
			}
			writeTestError(t, w, 404, "not found")
			return true
		}
		p.set("active")
		return editNamedLookup(t, p, w, n, scenario)
	}
}

// TestNamedTimeoutGoesByTheUIDOnceProven checks that after a 504 names the
// cluster and a read confirms the token, the UID identifies the cluster even
// if the token changes.
func TestNamedTimeoutGoesByTheUIDOnceProven(t *testing.T) {
	p, made := applyNamedTimeout(t, "tagAfter")
	p.mu.Lock()
	uid := p.body["uid"]
	p.mu.Unlock()
	if errs := diagnosticErrors(made.diags); len(errs) != 0 || made.state.IsNull() {
		t.Fatalf("the create lost its own cluster: %v", errs)
	}
	if got := privateUID(t, made.private); got != uid {
		t.Errorf("recorded UID %q, want %q", got, uid)
	}
}

func namedTimeoutCase(t *testing.T, scenario string) {
	p, first := applyNamedTimeout(t, scenario)
	if len(diagnosticErrors(first.diags)) == 0 || !first.state.IsNull() {
		t.Errorf("unproved cluster retained or accepted: %v %s", first.state, protoDiagText(first.diags))
	}
	if p.sent("DELETE", "")+p.sent("PATCH", "") != 0 {
		t.Error("wrote to an unproved cluster")
	}
}

func applyNamedTimeout(t *testing.T, scenario string) (*slowPlatform, applied) {
	t.Helper()
	p := hardwarePlatform(t, "cluster")
	k := pendingKinds()["cluster"]
	cfg := k.plan(t, k.build(&Meta{}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	handler := namedTimeoutHandler(t, p, scenario, cancel)
	r := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, cfg, nil, &protocolHandlerProvider{aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}, handler: handler, t: t})
	null := tftypes.NewValue(r.obj, nil)
	return p, r.apply(ctx, null, r.plan(null, nil))
}

func recoveryValue(t *testing.T, s tftypes.Value, key string) tftypes.Value {
	t.Helper()
	var attrs map[string]tftypes.Value
	if err := s.As(&attrs); err != nil {
		t.Fatal(err)
	}
	return attrs[key]
}

func TestFileStoreUsesOneResumeObservation(t *testing.T) {
	for _, scenario := range []string{"failedThenActive", "stale", "legacy", "refreshSplit"} {
		t.Run(scenario, func(t *testing.T) {
			storeObservationCase(t, scenario)
		})
	}
}

func storeObservationCase(t *testing.T, scenario string) {
	p, r := resumableRunWithTimeouts(t, "file store", nil)
	p.body["etag"] = "initial"
	first := interruptedCreate(r, p)
	if scenario == "legacy" {
		first.private = legacyUID(t, protocolPrivateUID(t, first.private))
	}
	n := 0
	p.setAnswer(func(req *http.Request, b map[string]any) {
		if !strings.HasSuffix(req.URL.Path, "/"+p.id) {
			return
		}
		n++
		if scenario == "refreshSplit" {
			if n == 1 {
				b["state"] = "active"
				b["reconciling"] = true
			} else {
				b["state"] = "failed"
			}
		}
	})
	s, priv := r.read(first.state, first.private)
	pl := r.plan(s, priv)
	if scenario == "refreshSplit" {
		if n != 1 || stateOf(t, s) != "active" || !r3Marker(t, priv) || pl.state.Equal(s) {
			t.Errorf("refresh mixed %d observations or dropped recovery", n)
		}
		return
	}
	checkStoreProjection(t, p, r, scenario, s, pl)
}

func checkStoreProjection(t *testing.T, p *slowPlatform, r *protocolRun, scenario string, s tftypes.Value, pl protoPlan) {
	p.settle()
	n := 0
	p.setAnswer(func(req *http.Request, b map[string]any) {
		if !strings.HasSuffix(req.URL.Path, "/"+p.id) {
			return
		}
		n++
		b["etag"] = "new"
		if n == 2 && scenario == "failedThenActive" {
			b["state"] = "failed"
		}
		if scenario == "stale" && n > 2 {
			b["etag"] = "later"
		}
	})
	got := r.apply(t.Context(), s, pl)
	if n != 2 {
		t.Errorf("read %d times, want one poll and one projection", n)
	}
	if scenario == "failedThenActive" {
		if len(diagnosticErrors(got.diags)) == 0 || r3Marker(t, got.private) {
			t.Error("failed projection did not end recovery with an error")
		}
		return
	}
	if len(diagnosticErrors(got.diags)) != 0 || !recoveryValue(t, got.state, "etag").Equal(str("new")) || r3Marker(t, got.private) {
		t.Errorf("stale or unfinished state: %v %s", got.state, protoDiagText(got.diags))
	}
}

func TestKeptClusterRecovery(t *testing.T) {
	for _, scenario := range []string{"cancel", "teardown", "readback", "busyRetag", "resumeTeardown"} {
		t.Run(scenario, func(t *testing.T) {
			keptRecoveryCase(t, scenario)
		})
	}
}

func keptRecoveryCase(t *testing.T, scenario string) {
	p := hardwarePlatform(t, "cluster")
	settings := map[string]tftypes.Value{onCreateTimeoutAttribute: str("keep")}
	if scenario == "cancel" {
		settings[onFailedAttribute] = str(failedKept) // Otherwise the apply fails, and the next plan replaces the cluster.
	}
	r := hardwareRun(t, "cluster", p, settings, nil)
	first := startKeptRecovery(t, p, r, scenario)
	if scenario == "teardown" {
		checkTeardown(t, first)
		return
	}
	if first.state.IsNull() || len(diagnosticErrors(first.diags)) != 0 || !r3Marker(t, first.private) {
		t.Fatalf("did not keep the pending create: %s", protoDiagText(first.diags))
	}
	if scenario == "readback" {
		p.setAnswer(nil)
		p.set("updating")
	}
	if scenario == "busyRetag" {
		p.set("updating")
		r.config = withValues(t, r.config, map[string]tftypes.Value{onDestroyBusyAttribute: str("wait"), createTokenAttribute: str("added")})
	}
	s, priv := r.read(first.state, first.private)
	pl := r.plan(s, priv)
	if pl.state.Equal(s) {
		t.Fatal("no recovery planned")
	}
	if scenario == "readback" {
		return
	}
	duringRecovery(p, scenario)
	var got applied
	if scenario == "busyRetag" {
		got = interruptApplyAfterReads(r, p, s, pl, 1)
	} else {
		got = r.apply(t.Context(), s, pl)
	}
	checkClusterRecovery(t, p, scenario, first, got)
}

func startKeptRecovery(t *testing.T, p *slowPlatform, r *protocolRun, scenario string) applied {
	if scenario == "teardown" {
		p.createState = "deleting"
	}
	if scenario == "readback" {
		p.createState = "active"
		n := 0
		p.answer = func(req *http.Request, b map[string]any) {
			if strings.HasSuffix(req.URL.Path, "/"+p.id) {
				n++
				if n > 2 {
					b["state"] = "updating"
				}
			}
		}
	}
	null := tftypes.NewValue(r.obj, nil)
	plan := r.plan(null, nil)
	switch scenario {
	case "teardown":
		return r.apply(t.Context(), null, plan)
	case "cancel":
		return interruptedApply(r, p, null, plan)
	case "readback":
		// Allow the final readback to report updating before stopping its wait.
		return interruptApplyAfterReads(r, p, null, plan, 3)
	default:
		return interruptApplyAfterReads(r, p, null, plan, 1)
	}
}

func duringRecovery(p *slowPlatform, scenario string) {
	if scenario == "resumeTeardown" {
		p.set("deleting")
	}
	if scenario == "cancel" {
		// The user cancels while apply is polling. The platform acknowledges
		// cancellation before reporting the terminal state on the next poll.
		polls := 0
		p.setAnswer(func(req *http.Request, b map[string]any) {
			if req.Method != "GET" || !strings.HasSuffix(req.URL.Path, "/c1") {
				return
			}
			polls++
			if polls == 1 {
				b["operation"] = map[string]any{"status": "cancelling"}
				return
			}
			b["state"] = "failed"
			b["stateReason"] = "CANCELLED"
			b["operation"] = map[string]any{"status": "cancelled"}
		})
	}
}

func checkClusterRecovery(t *testing.T, p *slowPlatform, scenario string, first applied, got applied) {
	if scenario == "resumeTeardown" {
		checkTeardown(t, got)
		return
	}
	if p.sent("PATCH", "") != 0 || p.sent("DELETE", "") != 0 {
		t.Error("wrote during recovery")
	}
	if scenario == "busyRetag" {
		if !r3Marker(t, got.private) || len(diagnosticErrors(got.diags)) == 0 {
			t.Error("retag skipped recovery")
		}
		return
	}
	if len(diagnosticErrors(got.diags)) != 0 || !strings.Contains(protoDiagText(got.diags), "WARNING: The cluster create was cancelled") || stateOf(t, got.state) != "failed" || r3Marker(t, got.private) || protocolPrivateUID(t, got.private) != protocolPrivateUID(t, first.private) {
		t.Errorf("expected kept cancellation: %s", protoDiagText(got.diags))
	}
}

func checkTeardown(t *testing.T, got applied) {
	t.Helper()
	text := strings.Join(diagnosticErrors(got.diags), " ")
	if !strings.Contains(text, "404") || !strings.Contains(text, "deleting") || strings.Contains(text, "-replace") {
		t.Errorf("missing teardown advice: %s", protoDiagText(got.diags))
	}
}

func TestBindingResumesAcceptedTarget(t *testing.T) {
	for _, scenario := range []string{"lag", "edited", "drift", "secondStop"} {
		t.Run(scenario, func(t *testing.T) {
			bindingTargetCase(t, scenario)
		})
	}
}

func bindingTargetCase(t *testing.T, scenario string) {
	p, r, first := startVPCBindingResume(t, "create")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p.set("updating")
	if scenario == "lag" {
		p.setField("securityGroups", []any{"old"})
	}
	if scenario == "edited" {
		p.setAnswer(func(req *http.Request, b map[string]any) {
			if req.Method == "POST" {
				b["securityGroups"] = []any{"g2"}
			}
			if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/"+p.id) && b["state"] == "creating" {
				cancel()
			}
		})
		r.config = withValues(t, r.config, map[string]tftypes.Value{"security_groups": tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, []tftypes.Value{str("g2")})})
	}
	s, priv := r.read(first.state, first.private)
	pl := r.plan(s, priv)
	if scenario != "secondStop" {
		p.settle()
	}
	if scenario == "lag" {
		p.setField("securityGroups", []any{"g1"})
	}
	if scenario == "drift" {
		p.setField("securityGroups", []any{"g2"})
	}
	var got applied
	if scenario == "secondStop" {
		got = interruptedApply(r, p, s, pl)
	} else {
		got = r.apply(ctx, s, pl)
	}
	checkBindingTarget(t, p, r, scenario, got)
}

func checkBindingTarget(t *testing.T, p *slowPlatform, r *protocolRun, scenario string, got applied) {
	want := 1
	if scenario == "edited" {
		want++
	}
	if p.sent("POST", "") != want {
		t.Errorf("got %d posts, want %d", p.sent("POST", ""), want)
	}
	if scenario == "lag" {
		checkVPCBindingFinished(t, p, r, got, 1)
		return
	}
	if len(diagnosticErrors(got.diags)) == 0 {
		t.Error("unexpected success")
	}
	if scenario == "drift" {
		if !strings.Contains(protoDiagText(got.diags), "plan again") {
			t.Error("missing divergence guidance")
		}
	} else if !r3BindingMarker(t, got.private) {
		t.Error("lost pending render")
	}
}

func TestUnverifiedResumeKeepsIdentityAndRetry(t *testing.T) {
	for _, which := range []string{"last403", "uid", "split403", "splitUID", "unmarked", "missing", "failure"} {
		t.Run(which, func(t *testing.T) {
			networkRetryCase(t, which)
		})
	}
}

func networkRetryCase(t *testing.T, which string) {
	p, r := resumableRunWithTimeouts(t, "network", nil)
	p.createState = "updating"
	first := interruptedCreate(r, p)
	if which == "unmarked" {
		p.set("creating")
		first.private = nil
	}
	s, priv := r.read(first.state, first.private)
	pl := r.plan(s, priv)
	p.settle()
	n := 0
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p.setAnswer(func(req *http.Request, b map[string]any) {
		if !strings.HasSuffix(req.URL.Path, "/"+p.id) {
			return
		}
		n++
		editNetworkRead(p, b, n, which)
		if which == "unmarked" && n == 3 {
			cancel()
		}
	})
	got := r.apply(ctx, s, pl)
	p.setAnswer(nil)
	p.refuseRead(0)
	if strings.HasPrefix(which, "split") && n == 2 && len(diagnosticErrors(got.diags)) == 0 && !r3Marker(t, got.private) {
		return
	}
	checkNetworkRetry(t, p, r, which, first, got)
}

func editNetworkRead(p *slowPlatform, b map[string]any, n int, which string) {
	if n == 2 && which == "split403" {
		p.refuseRead()
	}
	if n == 3 && which == "splitUID" {
		b["uid"] = otherDeleteUID
	}
	if n == 1 && which == "last403" {
		p.refuseRead()
	}
	if n >= 2 && which == "uid" {
		b["uid"] = otherDeleteUID
	}
	if which == "missing" {
		delete(b, "state")
	}
	if which == "failure" {
		b["state"] = "failed"
	}
	if which == "unmarked" {
		b["state"] = "updating"
	}
}

func checkNetworkRetry(t *testing.T, p *slowPlatform, r *protocolRun, which string, first applied, got applied) {
	p.set("updating")
	s2, pr := r.read(got.state, got.private)
	if len(diagnosticErrors(got.diags)) == 0 {
		t.Error("inconclusive read succeeded")
	}
	if which == "failure" {
		if r3Marker(t, pr) {
			t.Error("terminal failure retained marker")
		}
		return
	}
	if (which == "last403" || which == "split403") && !strings.Contains(protoDiagText(got.diags), "403") {
		t.Error("lost HTTP error")
	}
	if !r3Marker(t, got.private) || !r3Marker(t, pr) || r.plan(s2, pr).state.Equal(s2) {
		t.Errorf("lost recovery: %s", protoDiagText(got.diags))
	}
	if which != "unmarked" && protocolPrivateUID(t, got.private) != protocolPrivateUID(t, first.private) {
		t.Error("lost held UID")
	}
}

// TestFailedTakeoverSendsNothing checks that takeover never changes the failed
// cluster. By default, apply fails without saving a row. With `on_failed =
// "keep"`, the provider records the cluster and the next
// refresh reads its settings.
func TestFailedTakeoverSendsNothing(t *testing.T) {
	for _, onFailed := range []string{"", failedKept} {
		t.Run("on_failed="+onFailed, func(t *testing.T) { checkFailedTakeover(t, onFailed) })
	}
}

func checkFailedTakeover(t *testing.T, onFailed string) {
	t.Helper()
	p := hardwarePlatform(t, "cluster")
	p.set("failed")
	p.body["tags"] = map[string]string{createTokenTag(): "token"}
	server := (claimAccessCase{}).server(t, p.handler())
	k := pendingKinds()["cluster"]
	cfg := k.plan(t, k.build(&Meta{}))
	cfg[createTokenAttribute] = str("token")
	cfg[onCreateTimeoutAttribute] = str("keep")
	if onFailed != "" {
		cfg[onFailedAttribute] = str(onFailed)
	}
	r := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, cfg, nil, &protocolHandlerProvider{aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}, handler: server.Config.Handler, t: t})
	null := tftypes.NewValue(r.obj, nil)
	pl := r.plan(null, nil)
	n := 0
	p.body["stateReason"] = "CANCELLED"
	p.answer = func(req *http.Request, b map[string]any) {
		if req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/c1") {
			n++
			if n > 2 {
				b["securityGroups"] = []any{"unexpected"}
			}
		}
	}
	got := r.apply(t.Context(), null, pl)
	if n := p.sent("PATCH", ""); n != 0 {
		t.Errorf("the takeover sent %d changes to a failed cluster", n)
	}
	if onFailed == "" {
		if len(diagnosticErrors(got.diags)) == 0 || !got.state.IsNull() {
			t.Errorf("want an error and no row: %s", protoDiagText(got.diags))
		}
		return
	}
	if len(diagnosticErrors(got.diags)) != 0 || stateOf(t, got.state) != failedState {
		t.Fatalf("want the failed cluster in state: %s", protoDiagText(got.diags))
	}
	fresh, _ := r.read(got.state, got.private)
	if groups := recoveryValue(t, fresh, "security_groups"); !groups.Equal(tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, []tftypes.Value{str("unexpected")})) {
		t.Errorf("state records security groups %v, not the cluster's", groups)
	}
}

func TestSparseClusterOwnership(t *testing.T) {
	for _, scenario := range []string{"fullAnswer", "sameRequest", "answerWithoutUID", "named504", "realClaim", "failedEcho"} {
		t.Run(scenario, func(t *testing.T) {
			sparseOwnershipCase(t, scenario)
		})
	}
}

func sparseOwnershipCase(t *testing.T, scenario string) {
	p := hardwarePlatform(t, "cluster")
	p.createState = "active"
	server := (claimAccessCase{}).server(t, p.handler())
	k := pendingKinds()["cluster"]
	cfg := k.plan(t, k.build(&Meta{}))
	cfg[createTokenAttribute] = str("token")
	cfg[onCreateTimeoutAttribute] = str("keep")
	build := func(h http.Handler) *protocolRun {
		return newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, cfg, nil, &protocolHandlerProvider{aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}, handler: h, t: t})
	}
	r := build(server.Config.Handler)
	null := tftypes.NewValue(r.obj, nil)
	var first applied
	if scenario != "sameRequest" {
		first = r.apply(t.Context(), null, r.plan(null, nil))
		if first.state.IsNull() {
			t.Fatal(first.diags)
		}
	}
	if scenario == "realClaim" {
		p.set("creating")
	}
	if scenario == "failedEcho" {
		p.set("failed")
		p.body["stateReason"] = "CANCELLED"
	}
	intercept := false
	handler := sparseHandler(t, p, server.Config.Handler, scenario, &intercept)
	r2 := build(handler)
	pl := r2.plan(null, nil)
	intercept = true
	var got applied
	if scenario == "sameRequest" || scenario == "realClaim" {
		got = interruptApplyAfterReads(r2, p, null, pl, 2)
	} else {
		got = r2.apply(t.Context(), null, pl)
	}
	checkSparseClaim(t, scenario, first, got)
}

func sparsePost(t *testing.T, p *slowPlatform, w http.ResponseWriter, req *http.Request, scenario string) {

	w.Header().Set("Content-Type", "application/json")
	if scenario == "sameRequest" {
		tags := postedTags(t, req)
		p.body["tags"] = tags
		p.set("creating")
	}
	if scenario == "named504" {
		w.WriteHeader(504)
		writeNamedTimeout(t, w)
		return
	}
	w.WriteHeader(201)
	if scenario == "fullAnswer" {
		writeJSON(w, map[string]any{"id": "c1", "uid": p.body["uid"]})
		return
	}
	writeJSON(w, map[string]any{"id": "c1"})
}

func sparseHandler(t *testing.T, p *slowPlatform, next http.Handler, scenario string, intercept *bool) http.Handler {
	sent := false
	handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if *intercept && scenario != "realClaim" && scenario != "failedEcho" {
			if !sent && req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/c1") {
				writeTestError(t, w, 404, "not found")
				return
			}
			if req.Method == "POST" {
				sent = true
				sparsePost(t, p, w, req, scenario)
				return
			}
		}
		if scenario == "failedEcho" && req.Method == "PATCH" {
			tags := postedTags(t, req)
			writeJSON(w, map[string]any{"tags": tags, "uid": otherDeleteUID, "id": "wrong", "state": "active"})
			return
		}
		next.ServeHTTP(w, req)
	})
	return handler
}

func checkSparseClaim(t *testing.T, scenario string, first, got applied) {
	text := protoDiagText(got.diags)
	switch scenario {
	case "sameRequest":
		if got.state.IsNull() || len(diagnosticErrors(got.diags)) != 0 || !r3Marker(t, got.private) || stateOf(t, got.state) != "creating" {
			t.Errorf("lost accepted POST: %s", text)
		}
	case "failedEcho":
		if len(diagnosticErrors(got.diags)) == 0 || !got.state.IsNull() || !strings.Contains(text, "The cluster this apply found has failed") {
			t.Errorf("expected an error over the failed cluster and no row: %s", text)
		}
	case "realClaim":
		if !got.state.IsNull() || len(diagnosticErrors(got.diags)) == 0 || strings.Contains(text, "State records it untainted") {
			t.Errorf("expected refusal without retention advice: %s", text)
		}
	default:
		if got.state.IsNull() || len(diagnosticErrors(got.diags)) != 0 {
			t.Fatalf("claim failed: %s", text)
		}
		if uid := protocolPrivateUID(t, got.private); uid != protocolPrivateUID(t, first.private) {
			t.Errorf("the row is bound to %q, not to the cluster the create found", uid)
		}
	}
}

func TestMixedUpdateClearsCreateMarker(t *testing.T) {
	for _, kind := range []string{"network", "security group", "file store", "instance group"} {
		t.Run(kind, func(t *testing.T) {
			p, r := resumableRunWithTimeouts(t, kind, nil)
			first := interruptedCreate(r, p)
			s, pr := r.read(first.state, first.private)
			r.config = withValues(t, r.config, map[string]tftypes.Value{"description": str("changed")})
			pl := r.plan(s, pr)
			p.settle()
			p.setField("description", "changed")
			got := r.apply(t.Context(), s, pl)
			if len(diagnosticErrors(got.diags)) != 0 || stateOf(t, got.state) != "active" || r3Marker(t, got.private) {
				t.Errorf("mixed update did not clear marker: %s", protoDiagText(got.diags))
			}
			if kind != "file store" {
				p.set("updating")
				s2, pr2 := r.read(got.state, got.private)
				if r3Marker(t, pr2) || !r.plan(s2, pr2).state.Equal(s2) {
					t.Error("unrelated update triggered create recovery")
				}
			}
		})
	}
}

func postedTags(t *testing.T, req *http.Request) map[string]any {
	t.Helper()
	var obj struct{ Tags map[string]any }
	if err := json.NewDecoder(req.Body).Decode(&obj); err != nil {
		t.Error(err)
	}
	return obj.Tags
}

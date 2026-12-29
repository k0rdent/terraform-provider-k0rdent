package provider

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestClusterLostReplyKeepsVerifiedUIDThroughReadback(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		durable, changed bool
	}{
		{"configured token, same UID", true, false},
		{"configured token, changed UID", true, true},
		{"fresh token, same UID", false, false},
		{"fresh token, changed UID", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, uid := runClusterLostReply(t, tc.durable, tc.changed)
			checkLostReplyState(t, got, uid, tc.durable, tc.changed)
		})
	}
}

// checkLostReplyState checks the row a lost reply's verified UID leaves. A
// readback that then reports another UID is the identity error, even under
// `keep`, with nothing left unsettled. With a durable token the row is
// cleared for the next apply to claim the cluster by that token. Without one
// the row holds the verified UID for Terraform to taint. A readback that
// reports the same UID settles the create.
func checkLostReplyState(t *testing.T, got applied, uid string, durable, changed bool) {
	t.Helper()
	text := protoDiagText(got.diags)
	switch {
	case changed:
		checkLostReplyIdentityError(t, got, durable)
	case len(diagnosticErrors(got.diags)) != 0:
		t.Fatalf("expected no error with the same UID, got %s", text)
	}
	if changed && durable {
		if !got.state.IsNull() {
			t.Errorf("want the row cleared for the next apply's claim, got %s", text)
		}
		return
	}
	checkLostReplyRow(t, got, uid, changed)
}

// checkLostReplyIdentityError checks the one identity error a changed UID
// gives, and its advice: the claim a durable token makes, or an untaint.
func checkLostReplyIdentityError(t *testing.T, got applied, durable bool) {
	t.Helper()
	text := protoDiagText(got.diags)
	advice := "terraform untaint"
	if durable {
		advice = "state records no cluster"
		for _, fragment := range []string{"reads the cluster at that ID first", "With `adopt_only`, that apply records the cluster and sends nothing."} {
			if !strings.Contains(text, fragment) {
				t.Errorf("want advice containing %q, got %s", fragment, text)
			}
		}
	} else if strings.Count(text, "Replacement can destroy the held object") != 1 {
		t.Errorf("want the replacement risk once, got %s", text)
	}
	if errs := diagnosticErrors(got.diags); len(errs) != 1 || !strings.Contains(errs[0], "Could not confirm the cluster's identity") ||
		!strings.Contains(errs[0], advice) || strings.Contains(text, "WARNING: Could not confirm the cluster after create") {
		t.Errorf("want only the identity error saying %q, got %s", advice, text)
	}
}

// checkLostReplyRow checks a row that holds the verified UID, settled when
// the readback matched and with `state` unset when it didn't.
func checkLostReplyRow(t *testing.T, got applied, uid string, changed bool) {
	t.Helper()
	text := protoDiagText(got.diags)
	if got.state.IsNull() {
		t.Fatalf("expected a row for %s, got %s", uid, text)
	}
	if valueUID(t, got.state) != uid || protocolPrivateUID(t, got.private) != uid {
		t.Errorf("public and private state must retain the verified UID %s", uid)
	}
	if r3Marker(t, got.private) {
		t.Errorf("expected no unfinished create, got %s", text)
	}
	want := settledState
	if changed {
		want = "" // The readback couldn't confirm readiness.
	}
	if state := protoStateOf(t, got.state); state != want {
		t.Errorf("readback state = %q, want %q", state, want)
	}
}

func runClusterLostReply(t *testing.T, durable, changed bool) (applied, string) {
	t.Helper()
	p := hardwarePlatform(t, "cluster")
	uid, ok := p.body["uid"].(string)
	if !ok || uid == "" {
		t.Fatal("cluster fixture needs a UID")
	}
	var reads atomic.Int32
	p.answer = lostReplyReads(t, &reads, durable, changed)
	inner := p.handler()
	server := (claimAccessCase{}).server(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/clusters") {
			inner.ServeHTTP(httptest.NewRecorder(), r)
			loseAnswer(t, w)
			return
		}
		inner.ServeHTTP(w, r)
	}))
	kind := pendingKinds()["cluster"]
	config := kind.plan(t, kind.build(&Meta{}))
	config[onCreateTimeoutAttribute] = str(createTimeoutKeeps)
	if durable {
		config[createTokenAttribute] = str("durable-token")
	}
	run := newProtocolRun(t, server.URL, clusterResourceSuffix, config, map[string]string{"create": "5s"})
	null := tftypes.NewValue(run.obj, nil)
	got := run.apply(t.Context(), null, run.plan(null, nil))
	checkStoppedCreateWrites(t, p)
	want := int32(3)
	if durable {
		want = 4 // A takeover compares the fixed settings before it waits.
	}
	if n := reads.Load(); n != want {
		t.Fatalf("got %d cluster reads after POST, want lookup, poll and readback, and with a durable token a comparison. Diagnostics: %s", n, protoDiagText(got.diags))
	}
	return got, uid
}

func lostReplyReads(t *testing.T, reads *atomic.Int32, durable, changed bool) func(*http.Request, map[string]any) {
	t.Helper()
	return func(r *http.Request, body map[string]any) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/c1") || body["state"] == "" {
			return
		}
		// The lookup sees the admitted row with the POST's tags. The poll
		// sees it active. Only the final read can name another UID.
		n := reads.Add(1)
		if n == 1 {
			checkLostReplyTags(t, body, durable)
		}
		if durable {
			n-- // The takeover's comparison comes before the poll.
		}
		if n >= 2 {
			body["state"] = settledState
		}
		if n == 3 && changed {
			body["uid"] = identityOther
		}
	}
}

func checkLostReplyTags(t *testing.T, body map[string]any, durable bool) {
	t.Helper()
	tags, ok := body["tags"].(map[string]any)
	if !ok {
		t.Error("lookup returned no cluster tags")
		return
	}
	token := createTokenOfFreeform(&tags)
	if token == "" || (token == "durable-token") != durable {
		t.Error("lookup returned an unexpected create token")
	}
}

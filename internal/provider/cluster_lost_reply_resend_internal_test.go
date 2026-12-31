package provider

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestClusterLostReplyKeepsVerifiedUIDAfterResendConflict(t *testing.T) {
	t.Parallel()
	p := hardwarePlatform(t, "cluster")
	uid, ok := p.body["uid"].(string)
	if !ok || uid == "" || uid == identityOther {
		t.Fatal("the original cluster needs a distinct UID")
	}
	var reads atomic.Int32
	p.answer = lostReplyReads(t, &reads, true, true)
	inner := p.handler()

	var mu sync.Mutex
	var first *http.Request
	var posts, absent int
	server := (claimAccessCase{}).server(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/clusters"):
			posts++
			if posts == 1 {
				first = copyDelayedClusterRequest(t, r)
				loseAnswer(t, w)
				return
			}
			// Admit only the original request, with its own token and receipt.
			if posts == 2 && first != nil {
				inner.ServeHTTP(httptest.NewRecorder(), first)
			}
			writeTestError(t, w, http.StatusConflict, "already exists")
		case posts == 1 && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/c1"):
			absent++
			writeTestError(t, w, http.StatusNotFound, "not found")
		default:
			inner.ServeHTTP(w, r)
		}
	}))

	kind := pendingKinds()["cluster"]
	config := kind.plan(t, kind.build(&Meta{}))
	config[onCreateTimeoutAttribute] = str(createTimeoutKeeps)
	config[createTokenAttribute] = str("durable-token")
	run := newProtocolRun(t, server.URL, clusterResourceSuffix, config, map[string]string{"create": "5s"})
	null := tftypes.NewValue(run.obj, nil)
	got := run.apply(t.Context(), null, run.plan(null, nil))

	mu.Lock()
	defer mu.Unlock()
	checkDelayedCreateSequence(t, posts, absent, reads.Load(), got)
	checkStoppedCreateWrites(t, p)
	checkLostReplyState(t, got, uid, true, true)
}

func copyDelayedClusterRequest(t *testing.T, r *http.Request) *http.Request {
	t.Helper()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		t.Error(err)
		return nil
	}
	first := r.Clone(t.Context())
	first.Body = io.NopCloser(bytes.NewReader(body))
	return first
}

func checkDelayedCreateSequence(t *testing.T, posts, absent int, reads int32, got applied) {
	t.Helper()
	if posts != 2 || absent < 2 || reads != 4 {
		t.Fatalf("want a lost POST, 404s until the resend, a 409 on resend, lookup, comparison, poll and readback. Got %d POSTs, %d absence checks and %d reads. %s",
			posts, absent, reads, protoDiagText(got.diags))
	}
}

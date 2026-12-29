package acceptance

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

func TestPipelineOwnCreatedRequiresAnAcceptedUID(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		if _, err := io.WriteString(w, `{"uid":"uid-a"}`); err != nil {
			t.Error(err)
		}
	}))
	p := newPipelineDeletionFixture(t, server)
	p.owned = make(map[string]bool)
	p.recorder.setResponseEdit(func(resp *http.Response) error {
		return editPipelineResponseBody(resp, func(row map[string]any) { row["uid"] = "uid-b" })
	})
	p.api(t.Context(), http.MethodPost, clusterCollection, nil, http.StatusCreated)
	if err := p.tryOwnCreated("uid-b"); err == nil || !strings.Contains(err.Error(), "Another cluster may have taken the name") {
		t.Errorf("claiming an unrecorded UID returned %v, want a possible replacement error", err)
	}
	if len(p.owned) != 0 {
		t.Errorf("refusing ownership changed the owned UIDs: %v", p.owned)
	}
	p.ownCreated("uid-a")
	if !p.owned["uid-a"] {
		t.Error("the original create UID wasn't recorded as owned")
	}
}

func TestPipelineSeedRefusesReplacement(t *testing.T) {
	t.Parallel()
	const child = "K0RDENT_TEST_SEED_REPLACEMENT"
	if os.Getenv(child) != "" {
		replacement := pipelineCleanupStep{method: http.MethodGet, status: http.StatusOK, body: `{"uid":"uid-b","state":"active"}`}
		p := pipelineCleanupFixture(t,
			pipelineCleanupStep{method: http.MethodPost, status: http.StatusCreated, body: `{"uid":"uid-a"}`},
			replacement, replacement,
		)
		p.owned = make(map[string]bool)
		p.token = "seed-token"
		t.Cleanup(func() {
			p.cleanup()
			if p.owned["uid-a"] && len(p.owned) == 1 {
				t.Log("seed owns only uid-a")
			}
		})
		p.seed(p.token)
		return
	}
	out := failedChild(t, "TestPipelineSeedRefusesReplacement", child+"=1")
	for _, want := range []string{
		`the seed create answered with UID "uid-a", but the platform now has UID "uid-b"`,
		"seed owns only uid-a", "cleanup refused unowned UID uid-b: /fixture (UID uid-b)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the seed test didn't say %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "unexpected cleanup request") {
		t.Errorf("the seed test sent an unexpected request:\n%s", out)
	}
}

func TestPipelineCleanupLeavesReplacementAfterUncertainWrite(t *testing.T) {
	t.Parallel()
	const child = "K0RDENT_TEST_CLEANUP_REPLACEMENT"
	if method := os.Getenv(child); method != "" {
		cleanupWithReplacement(t, method)
		return
	}
	for _, method := range []string{http.MethodDelete, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			out := failedChild(t, "TestPipelineCleanupLeavesReplacementAfterUncertainWrite", child+"="+method)
			if !strings.Contains(out, "cleanup stopped because UID changed from fixture to replacement") ||
				!strings.Contains(out, "the platform got 1 cleanup write") || strings.Contains(out, "unexpected cleanup write") {
				t.Errorf("cleanup should stop after one %s and a changed UID:\n%s", method, out)
			}
		})
	}
}

func cleanupWithReplacement(t *testing.T, method string) {
	t.Helper()
	path, state, status := "/fixture", "active", http.StatusGatewayTimeout
	if method == http.MethodPost {
		path, state, status = "/fixture/cancel", "creating", http.StatusTooManyRequests
	}
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && req.URL.Path == "/fixture" {
			uid, current := "fixture", state
			if writes.Load() > 0 {
				uid, current = "replacement", "active"
			}
			if _, err := fmt.Fprintf(w, `{"uid":%q,"state":%q,"operation":{"executionId":"creating-it"}}`, uid, current); err != nil {
				t.Error(err)
			}
			return
		}
		if writes.Add(1) != 1 || req.Method != method || req.URL.Path != path {
			t.Errorf("unexpected cleanup write: %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(status)
	}))
	p := newPipelineDeletionFixture(t, server)
	p.owned = map[string]bool{"fixture": true}
	p.cleanup()
	t.Logf("the platform got %d cleanup write(s)", writes.Load())
}

func TestPipelineCleanupRetriesCancelAfterReadingUID(t *testing.T) {
	t.Parallel()
	creating := func(execution string) pipelineCleanupStep {
		return pipelineCleanupStep{method: http.MethodGet, status: http.StatusOK,
			body: fmt.Sprintf(`{"uid":"fixture","state":"creating","operation":{"executionId":%q}}`, execution)}
	}
	p := pipelineCleanupFixture(t,
		creating("initial"), creating("first"),
		pipelineCleanupStep{method: http.MethodPost, status: http.StatusTooManyRequests, cancelExecution: "first"},
		creating("second"),
		pipelineCleanupStep{method: http.MethodPost, status: http.StatusNoContent, cancelExecution: "second"},
		creating("second"),
		pipelineCleanupStep{method: http.MethodDelete, status: http.StatusNoContent},
		pipelineCleanupStep{method: http.MethodGet, status: http.StatusNotFound},
	)
	if !p.cleanup() {
		t.Error("cleanup didn't confirm absence after the retried cancel")
	}
}

func TestPipelineCleanupCancelsAStuckUpdate(t *testing.T) {
	t.Parallel()
	updating := pipelineCleanupStep{method: http.MethodGet, status: http.StatusOK,
		body: `{"uid":"fixture","state":"updating","operation":{"executionId":"growing"}}`}
	p := pipelineCleanupFixture(t, updating, updating,
		pipelineCleanupStep{method: http.MethodPost, status: http.StatusAccepted, cancelExecution: "growing"},
		updating,
		pipelineCleanupStep{method: http.MethodDelete, status: http.StatusConflict},
		pipelineCleanupStep{method: http.MethodGet, status: http.StatusOK, state: "active"},
		pipelineCleanupStep{method: http.MethodDelete, status: http.StatusNoContent},
		pipelineCleanupStep{method: http.MethodGet, status: http.StatusNotFound},
	)
	if !p.cleanup() {
		t.Error("cleanup didn't confirm absence after it canceled the update")
	}
}

func TestPipelineCleanupNamesWhatIsLeft(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodDelete {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		answerCluster(t, w, "held-uid", "active")
	}))
	p := newPipelineDeletionFixture(t, server)
	p.path = goneFixturePath
	const where = "one (UID held-uid, project demo, region east)"
	err := p.tryRemoveCleanupUID(t.Context(), "held-uid")
	if err == nil || !strings.Contains(err.Error(), "cleanup didn't remove "+where) {
		t.Errorf("the refused cleanup says %v, want %q", err, where)
	}
	p.owned = map[string]bool{"held-uid": true}
	if got := p.describeOwned(); got != where {
		t.Errorf("an unread cluster is %q, want %q", got, where)
	}
}

func TestPipelineRecorderKeepsTheUIDOfAnAbandonedCreate(t *testing.T) {
	t.Parallel()
	for name, path := range map[string]string{
		"cluster": clusterCollection,
		"network": strings.TrimSuffix(clusterCollection, "/compute/clusters") + "/networking/networks",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, answered := abandonCreate(t, path)
			if !testwait.Within(t.Context(), 5*time.Second, 10*time.Millisecond, func(context.Context) bool { return answered.Load() }) {
				t.Fatal("the create ended with its runner, before the recorder had the platform's answer")
			}
			if path == clusterCollection {
				p.ownCreated("uid-a")
			}
		})
	}
}

// abandonCreate cancels a create after the platform receives it. The returned
// flag indicates when the recorder receives the response.
func abandonCreate(t *testing.T, path string) (*pipelineRun, *atomic.Bool) {
	t.Helper()
	asked := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if _, err := io.Copy(io.Discard, req.Body); err != nil {
			t.Error(err)
		}
		close(asked)
		select {
		case <-req.Context().Done():
			return
		case <-time.After(300 * time.Millisecond):
		}
		w.WriteHeader(http.StatusCreated)
		if _, err := io.WriteString(w, `{"uid":"uid-a"}`); err != nil {
			t.Error(err)
		}
	}))
	p := newPipelineDeletionFixture(t, server)
	p.owned = make(map[string]bool)
	var answered atomic.Bool
	p.recorder.setResponseEdit(func(*http.Response) error {
		answered.Store(true)
		return nil
	})
	ctx, kill := context.WithCancel(t.Context())
	go func() {
		<-asked
		kill()
	}()
	if _, _, err := p.send(ctx, http.MethodPost, path, nil, []int{http.StatusCreated}); err == nil {
		t.Fatal("the create got its answer, so nothing abandoned it")
	}
	return p, &answered
}

package acceptance

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

var cleanupCreating = pipelineCleanupStep{method: http.MethodGet, status: http.StatusOK,
	body: `{"uid":"fixture","state":"creating","operation":{"executionId":"create"}}`}

var cleanupCreatingWrites = []pipelineCleanupStep{
	{method: http.MethodPost, status: http.StatusNoContent},
	cleanupCreating,
	{method: http.MethodDelete, status: http.StatusNoContent},
	{method: http.MethodGet, status: http.StatusNotFound},
}

func TestPipelineCleanupWaitsForHardwareCreate(t *testing.T) { //nolint:paralleltest // changes the pipeline landscape
	setCleanupLandscape(t, true, "https://hardware.example", "")
	synctest.Test(t, func(t *testing.T) {
		p := creatingCleanupFixture(t, cleanupCreating, cleanupCreating,
			pipelineCleanupStep{method: http.MethodGet, status: http.StatusServiceUnavailable},
			cleanupCreating,
			pipelineCleanupStep{method: http.MethodGet, status: http.StatusForbidden},
			pipelineCleanupStep{method: http.MethodGet, status: http.StatusOK, body: `{"uid":"fixture","state":"active"}`},
			pipelineCleanupStep{method: http.MethodDelete, status: http.StatusNoContent},
			pipelineCleanupStep{method: http.MethodGet, status: http.StatusNotFound},
		)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		if err := p.tryRemoveCleanupUID(ctx, "fixture"); err != nil {
			t.Fatal(err)
		}
	})
}

func TestPipelineCleanupWaitsWhenHardwareClusterBecomesBusyAgain(t *testing.T) { //nolint:paralleltest // changes the pipeline landscape
	setCleanupLandscape(t, true, "https://hardware.example", "")
	for _, tc := range []struct{ name, body string }{
		{"with an execution", `{"uid":"fixture","state":"updating","operation":{"executionId":"scale"}}`},
		{"without an execution", `{"uid":"fixture","state":"updating"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				updating := pipelineCleanupStep{method: http.MethodGet, status: http.StatusOK, body: tc.body}
				p := creatingCleanupFixture(t, cleanupCreating,
					pipelineCleanupStep{method: http.MethodGet, status: http.StatusOK, body: `{"uid":"fixture","state":"active"}`},
					pipelineCleanupStep{method: http.MethodDelete, status: http.StatusConflict},
					updating, updating,
					pipelineCleanupStep{method: http.MethodGet, status: http.StatusOK, body: `{"uid":"fixture","state":"failed"}`},
					pipelineCleanupStep{method: http.MethodDelete, status: http.StatusNoContent},
					pipelineCleanupStep{method: http.MethodGet, status: http.StatusNotFound},
				)
				checkImmediateCreatingCleanup(t, p)
			})
		})
	}
}

func TestPipelineCleanupLeavesHardwareClusterWithUnknownState(t *testing.T) { //nolint:paralleltest // changes the pipeline landscape
	setCleanupLandscape(t, true, "https://hardware.example", "")
	missing := pipelineCleanupStep{method: http.MethodGet, status: http.StatusOK, body: `{"uid":"fixture"}`}
	unknown := pipelineCleanupStep{method: http.MethodGet, status: http.StatusOK, body: `{"uid":"fixture","state":"reconciling"}`}
	for _, tc := range []struct {
		name  string
		steps []pipelineCleanupStep
	}{
		{"omitted", []pipelineCleanupStep{missing, missing, missing, missing}},
		{"unrecognized after a conflict", []pipelineCleanupStep{
			cleanupCreating,
			{method: http.MethodGet, status: http.StatusOK, body: `{"uid":"fixture","state":"active"}`},
			{method: http.MethodDelete, status: http.StatusConflict},
			unknown, unknown,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := creatingCleanupFixture(t, tc.steps...)
				p.deleteInterval = 2 * time.Minute
				start := time.Now()
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
				defer cancel()
				err := p.tryRemoveCleanupUID(ctx, "fixture")
				if !errors.Is(err, errLeftCreating) || !strings.Contains(err.Error(), "/fixture (UID fixture)") {
					t.Errorf("cleanup returned %v, want the cluster named and left", err)
				}
				if got := time.Since(start); got != 5*time.Minute {
					t.Errorf("cleanup waited %s, want the original 5m deadline", got)
				}
			})
		})
	}
}

func TestPipelineFixtureDeleteWaitsForHardwareUpdate(t *testing.T) { //nolint:paralleltest // changes the pipeline landscape
	setCleanupLandscape(t, true, "https://hardware.example", "")
	synctest.Test(t, func(t *testing.T) {
		p := creatingCleanupFixture(t,
			pipelineCleanupStep{method: http.MethodGet, status: http.StatusOK, body: `{"uid":"fixture","state":"updating"}`},
			pipelineCleanupStep{method: http.MethodGet, status: http.StatusOK, body: `{"uid":"fixture","state":"failed"}`},
			pipelineCleanupStep{method: http.MethodDelete, status: http.StatusNoContent},
			pipelineCleanupStep{method: http.MethodGet, status: http.StatusNotFound},
		)
		p.owned = map[string]bool{"fixture": true}
		p.delete("fixture")
	})
}

func TestPipelineCleanupKeepsEarlyWritesOnFakeAndKind(t *testing.T) { //nolint:paralleltest // changes the pipeline landscape
	t.Run("fake", func(t *testing.T) {
		setCleanupLandscape(t, false, "https://fake.example", "")
		checkImmediateCreatingCleanup(t, immediateCreatingCleanup(t))
	})
	t.Run("kind", func(t *testing.T) {
		setCleanupLandscape(t, true, "http://127.0.0.1:8080", "kind-fixture")
		checkImmediateCreatingCleanup(t, immediateCreatingCleanup(t))
	})
}

func immediateCreatingCleanup(t *testing.T) *pipelineRun {
	t.Helper()
	return creatingCleanupFixture(t, append([]pipelineCleanupStep{cleanupCreating}, cleanupCreatingWrites...)...)
}

func checkImmediateCreatingCleanup(t *testing.T, p *pipelineRun) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := p.tryRemoveCleanupUID(ctx, "fixture"); err != nil {
		t.Fatal(err)
	}
}

// A cluster that never settles is left alone. Deleted while it's creating, it can
// take its server with it.
func TestPipelineCleanupLeavesAStuckCreate(t *testing.T) { //nolint:paralleltest // changes the pipeline landscape
	setCleanupLandscape(t, true, "https://hardware.example", "")
	for _, tc := range []struct{ budget, wait time.Duration }{
		{10 * time.Minute, 5 * time.Minute},
		{90 * time.Minute, 60 * time.Minute},
		{5 * time.Hour, cleanupCreateLimit},
	} {
		t.Run(tc.budget.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// The fixture refuses any request but these two reads.
				p := creatingCleanupFixture(t, cleanupCreating, cleanupCreating)
				p.deleteInterval = tc.wait + time.Second // the next poll would cross the bound
				start := time.Now()
				ctx, cancel := context.WithTimeout(t.Context(), tc.budget)
				defer cancel()
				err := p.tryRemoveCleanupUID(ctx, "fixture")
				if !errors.Is(err, errLeftCreating) || !strings.Contains(err.Error(), "/fixture (UID fixture)") {
					t.Errorf("the cleanup returned %v, want the cluster named and left", err)
				}
				if waited := time.Since(start); waited != tc.wait {
					t.Errorf("gave up after %s, want %s", waited, tc.wait)
				}
			})
		})
	}
}

func creatingCleanupFixture(t *testing.T, steps ...pipelineCleanupStep) *pipelineRun {
	t.Helper()
	calls := 0
	t.Cleanup(func() {
		if calls != len(steps) {
			t.Errorf("cleanup sent %d requests, want %d", calls, len(steps))
		}
	})
	client := &http.Client{Transport: capacityRoundTrip(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls > len(steps) || req.Method != steps[calls-1].method {
			t.Fatalf("unexpected cleanup request %d: %s %s", calls, req.Method, req.URL.Path)
		}
		step := steps[calls-1]
		body := step.body
		if step.status == http.StatusNotFound {
			body = pipelineNotFound
		}
		return &http.Response{StatusCode: step.status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	return &pipelineRun{
		client: client, cliRun: &cliRun{t: t}, name: "fixture", path: "/fixture",
		recorder:  &pipelineRecorder{endpoint: "https://fixture.example"},
		mintToken: func(context.Context) (string, error) { return "fixture", nil }, deleteInterval: time.Millisecond,
	}
}

func setCleanupLandscape(t *testing.T, useRealAPI bool, url, kubeContext string) {
	t.Helper()
	oldReal, oldEndpoint := realAPI, endpoint
	t.Cleanup(func() { realAPI, endpoint = oldReal, oldEndpoint })
	realAPI, endpoint = useRealAPI, url
	t.Setenv("REAL_API_KUBE_CONTEXT", kubeContext)
}

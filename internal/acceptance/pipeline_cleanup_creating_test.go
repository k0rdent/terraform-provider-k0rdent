package acceptance

import (
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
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

func TestPipelineCleanupCreateBound(t *testing.T) { //nolint:paralleltest // changes the pipeline landscape
	const child = "K0RDENT_TEST_CLEANUP_CREATE_BOUND"
	if os.Getenv(child) == "" {
		requireCleanupWarning(t, child, "/fixture (UID fixture)", 3)
		return
	}
	setCleanupLandscape(t, true, "https://hardware.example", "")
	for _, tc := range []struct{ budget, wait time.Duration }{
		{10 * time.Minute, 5 * time.Minute},
		{90 * time.Minute, 60 * time.Minute},
		{5 * time.Hour, cleanupCreateLimit},
	} {
		t.Run(tc.budget.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := creatingCleanupFixture(t, append([]pipelineCleanupStep{cleanupCreating, cleanupCreating}, cleanupCreatingWrites...)...)
				// The next poll would cross the bound. Use a short pause after the cancel.
				p.deleteInterval = tc.wait + time.Second
				start := time.Now()
				stub := p.client.Transport
				p.client.Transport = capacityRoundTrip(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodGet && time.Since(start) == tc.wait {
						p.deleteInterval = time.Millisecond
					}
					if r.Method == http.MethodPost {
						if elapsed := time.Since(start); elapsed != tc.wait {
							t.Errorf("canceled after %s, want %s", elapsed, tc.wait)
						}
					}
					return stub.RoundTrip(r)
				})
				ctx, cancel := context.WithTimeout(t.Context(), tc.budget)
				defer cancel()
				if err := p.tryRemoveCleanupUID(ctx, "fixture"); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func requireCleanupWarning(t *testing.T, child, cluster string, count int) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v", "-test.timeout=1m")
	cmd.Env = append(os.Environ(), "TF_ACC=", child+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("cleanup test exited with %v:\n%s", err, out)
	}
	if got := strings.Count(string(out), cluster+" was deleted while still creating, so the pool may not get its server back"); got != count {
		t.Errorf("got %d warnings, want %d:\n%s", got, count, out)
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

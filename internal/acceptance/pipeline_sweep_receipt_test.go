package acceptance

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func TestTheRecorderRefusesCreateWithoutAPendingReceipt(t *testing.T) {
	var creates atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		creates.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(upstream.Close)
	startSweepList(t, upstream.URL)
	t.Setenv(realapi.HardwareSweepNames, t.TempDir())
	lost := make(chan error, 2)
	recorder := newPipelineRecorderWithReporter(t, upstream.URL, func(err error) { lost <- err })
	path := sweepTarget(t, "subnet").list
	resp, err := harnessHTTP.Post(recorder.endpoint+path, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || creates.Load() != 0 {
		t.Errorf("client received %d and platform received %d creates, want 503 and no creates", resp.StatusCode, creates.Load())
	}
	want := "record POST " + path + " before sending"
	if len(lost) != 1 {
		t.Fatalf("reported %d receipt errors, want one containing %q", len(lost), want)
	}
	if err := <-lost; !strings.Contains(err.Error(), want) {
		t.Errorf("reported %v, want an error containing %q", err, want)
	}
}

package acceptance

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPipelineRecorderRewritesOnlyFirstTargetCreate(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if _, err := io.Copy(w, req.Body); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(upstream.Close)
	r := newPipelineRecorder(t, upstream.URL)
	r.failFirstCreate("target")
	for _, tc := range []struct{ id, want string }{
		{"different", "configured"},
		{"target", "fake-create-fails"},
		{"target", "configured"},
	} {
		post := fmt.Sprintf(`{"id":%q,"displayName":"configured","tags":{"example":"untouched"}}`, tc.id)
		resp, err := upstream.Client().Post(r.endpoint+clusterCollection, "application/json", strings.NewReader(post))
		if err != nil {
			t.Fatal(err)
		}
		requireRewriteBody(t, resp, tc.id, tc.want)
	}
	if r.failedCreates() != 1 || r.createCount() != 3 {
		t.Fatalf("create counts = %d rewritten, %d total, want 1 and 3", r.failedCreates(), r.createCount())
	}
}

func requireRewriteBody(t *testing.T, resp *http.Response, id, display string) {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	var row struct {
		ID, DisplayName string
		Tags            map[string]string
	}
	if err := json.NewDecoder(resp.Body).Decode(&row); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("create response status = %d, JSON error = %v", resp.StatusCode, err)
	}
	if row.ID != id || row.DisplayName != display || row.Tags["example"] != "untouched" {
		t.Fatalf("create body = %+v, want ID %q, display %q and unchanged tags", row, id, display)
	}
}

func TestPipelineRecorderRejectsForeignHostAndBrowsers(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("the recorder forwarded an unsafe request")
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)
	r := newPipelineRecorder(t, upstream.URL)
	for _, header := range []string{"Host", "Origin", "Sec-Fetch-Mode", "Sec-Fetch-Site"} {
		req, err := http.NewRequest(http.MethodGet, r.endpoint+clusterCollection, nil)
		if err != nil {
			t.Fatal(err)
		}
		if header == "Host" {
			req.Host = "elsewhere.invalid"
		} else {
			req.Header.Set(header, "untrusted")
		}
		resp, err := upstream.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("request with %s returned %d, want 403", header, resp.StatusCode)
		}
	}
}

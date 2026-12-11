package acceptance

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
)

func TestPipelineRecorderInterceptsOnlyTheFirstMatchingWrite(t *testing.T) {
	t.Parallel()
	path := clusterCollection + "/fixture"
	for _, tc := range []struct {
		name, method string
		status       int
	}{
		{"delete-504", http.MethodDelete, http.StatusGatewayTimeout},
		{"delete-drop", http.MethodDelete, 0},
		{"patch-503", http.MethodPatch, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var forwarded atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				forwarded.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(upstream.Close)
			fixture := pipelineRequest{method: tc.method, path: path, status: tc.status, fixture: true}
			r := newPipelineRecorder(t, upstream.URL)
			defer r.interceptWrite(t, fixture.method, path, fixture.status)()
			client := upstream.Client()
			send := func(method, path string, status int) {
				t.Helper()
				req, err := http.NewRequest(method, r.endpoint+path, nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := client.Do(req)
				if status == 0 && errors.Is(err, io.EOF) {
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				if resp.StatusCode != status {
					t.Fatalf("%s %s answered %d, want %d", method, path, resp.StatusCode, status)
				}
			}
			send(http.MethodGet, path, http.StatusNoContent)
			send(fixture.method, path+"-other", http.StatusNoContent)
			send(fixture.method, path, fixture.status)
			send(fixture.method, path, http.StatusNoContent)

			want := []pipelineRequest{
				{method: fixture.method, path: path + "-other", status: http.StatusNoContent},
				fixture,
				{method: fixture.method, path: path, status: http.StatusNoContent},
			}
			if n := forwarded.Load(); n != 3 {
				t.Fatalf("upstream saw %d requests, want only the three without a fixture answer", n)
			}
			if got := r.writesSince(0); !slices.Equal(got, want) {
				t.Fatalf("recorded writes = %v, want %v", got, want)
			}
		})
	}
}

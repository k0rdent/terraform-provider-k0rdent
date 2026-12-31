package realapi

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestWalkthroughFileStoreFailureChecksEveryRecordedServerHolder(t *testing.T) {
	t.Setenv(WalkthroughServerReceipts, "1")
	const group = "/v1/regions/other/projects/second/compute/instance-groups/returned-id"
	const cluster = "/v1/regions/other/projects/second/compute/clusters/returned-id"
	for _, tc := range []struct {
		name, path string
		status     int
	}{
		{name: "both gone"},
		{name: "cluster remains", path: cluster, status: http.StatusOK},
		{name: "instance group remains", path: group, status: http.StatusOK},
		{name: "read refused", path: group, status: http.StatusForbidden},
		{name: "gateway missing", path: group, status: http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bothRead := make(chan string, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == group || r.URL.Path == cluster {
					bothRead <- r.URL.Path
				}
				switch r.URL.Path {
				case tc.path:
					w.WriteHeader(tc.status)
					_, _ = fmt.Fprint(w, `{"message":"no route"}`)
				default:
					w.WriteHeader(http.StatusNotFound)
					_, _ = fmt.Fprint(w, `{"error":{"code":404,"message":"not found"}}`)
				}
			}))
			t.Cleanup(server.Close)
			t.Setenv(hardwareturn.DirEnv, t.TempDir())
			binding := SweepList{Path: filepath.Join(t.TempDir(), "sweep"), Run: "fixture", Endpoint: server.URL}
			if err := binding.start(); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{group, cluster} {
				req := &http.Request{Method: http.MethodPost, URL: &url.URL{Path: strings.TrimSuffix(path, "/returned-id")}}
				body := `{"id":"returned-id","uid":"aaaaaaaa-0000-4000-8000-000000000001"}`
				if err := RecordCreate(binding, &http.Response{Request: req, StatusCode: http.StatusCreated, Body: io.NopCloser(strings.NewReader(body))}); err != nil {
					t.Fatal(err)
				}
			}
			api, err := k0rdent.New(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			store, err := CheckWalkthroughFileStoreFailure(t.Context(), api, binding, "east", "demo", "run", false)
			if tc.path == "" && (err != nil || len(bothRead) != 2) ||
				tc.path != "" && (err == nil || !strings.Contains(err.Error(), fmt.Sprintf("region %q, project %q", "other", "second"))) {
				t.Errorf("read result for %s = %v, exact reads = %d", store, err, len(bothRead))
			}
		})
	}
}

func TestOnlyFileStoreErrorsRequiresStorageDiagnostics(t *testing.T) {
	t.Parallel()
	const diagnostic = "Error: Could not delete the file store\n\n  with k0rdent_file_store.this[0],\n"
	for _, tc := range []struct {
		log string
		ok  bool
	}{
		{diagnostic, true},
		{"Error: Could not delete the file store\n\nThe platform answered 400 Bad Request.", true},
		{"Error: Could not delete the file store\n  with k0rdent_kubernetes_cluster.this[0],\n", false},
		{diagnostic + "\nError: Cluster didn't delete\n  with k0rdent_kubernetes_cluster.this[0],\n", false},
		{"Error: Could not read the file store\n  with k0rdent_file_store.this[0],\n", false},
		{"Error: Unknown create failure for the file store\n\nWarning: file store\n  with k0rdent_file_store.this[0],\n", false},
		{"unexpected exit without a diagnostic", false},
	} {
		if got := OnlyFileStoreErrors(tc.log); got != tc.ok {
			t.Errorf("OnlyFileStoreErrors(%q) = %t, want %t", tc.log, got, tc.ok)
		}
	}
}

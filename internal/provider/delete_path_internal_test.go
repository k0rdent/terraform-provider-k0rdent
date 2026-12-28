package provider

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// TestDeletesAreSentToTheWatchedPath checks the exact request path because the
// test matches a dropped DELETE response by path.
func TestDeletesAreSentToTheWatchedPath(t *testing.T) {
	t.Parallel()
	sent := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			sent <- r.URL.EscapedPath()
		}
		if strings.HasSuffix(r.URL.Path, "/auth/token") {
			w.Header().Set("Content-Type", "application/json")
			if _, err := io.WriteString(w, `{"access_token":"t","token_type":"Bearer","expires_in":3600}`); err != nil {
				t.Errorf("write: %v", err)
			}
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	for _, suffix := range []string{"", "/", "//", "/Base", "/Base/", "/Base//", "/a%2Fb/"} {
		meta, err := newMeta(Settings{Endpoint: server.URL + suffix,
			Credential: CredentialSource{Kind: APIKeyCredential, APIKey: "k"}}, "test")
		if err != nil {
			t.Fatal(err)
		}
		watched, err := deleteRequestPath(k0rdent.NewDeleteNetworkRequest(deleteRequestOrigin(meta.Endpoint), "r", "p", "n"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := meta.Client.DeleteNetworkWithResponse(t.Context(), "r", "p", "n"); err != nil {
			t.Fatal(err)
		}
		if got := <-sent; got != watched {
			t.Errorf("endpoint path %q sent the delete to %s, but its lost answers are matched on %s", suffix, got, watched)
		}
	}
}

func TestNetworkReadsKeepTheConfiguredEndpoint(t *testing.T) {
	t.Parallel()
	for _, endpoint := range []string{
		"https://api.example.test/",
		"https://API.example.test:443",
		"http://localhost:80/",
		"https://api.example.test:8443/Base/",
		"https://api.example.test/base//",
		"https://api.example.test/a%2Fb//",
	} {
		meta, err := newMeta(Settings{Endpoint: endpoint,
			Credential: CredentialSource{Kind: APIKeyCredential, APIKey: "k"}}, "test")
		if err != nil {
			t.Fatal(err)
		}
		client, ok := meta.Client.ClientInterface.(*k0rdent.Client)
		if !ok {
			t.Fatalf("got client %T, want *k0rdent.Client", meta.Client.ClientInterface)
		}
		var got string
		client.Client = doerFunc(func(req *http.Request) (*http.Response, error) {
			got = req.URL.String()
			return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
		})
		if _, err := meta.Client.GetNetworkWithResponse(t.Context(), "r", "p", "n"); err != nil {
			t.Fatal(err)
		}
		want := strings.TrimSuffix(endpoint, "/") + "/v1/regions/r/projects/p/networking/networks/n"
		if got != want {
			t.Errorf("network read went to %q, want %q", got, want)
		}
	}
}

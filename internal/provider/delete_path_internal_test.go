package provider

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// A lost DELETE answer is matched by path, so the client has to send to the
// spelling that the match uses.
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

func TestEndpointSpellingsHaveOneForm(t *testing.T) {
	t.Parallel()
	for spelling, want := range map[string]string{
		"https://api.example.test/":           "https://api.example.test",
		"https://API.example.test:443":        "https://api.example.test",
		"http://localhost:80/":                "http://localhost",
		"https://api.example.test:8443/Base/": "https://api.example.test:8443/Base",
	} {
		if got := canonicalEndpoint(spelling); got != want {
			t.Errorf("canonicalEndpoint(%q) = %q, want %q", spelling, got, want)
		}
	}
}

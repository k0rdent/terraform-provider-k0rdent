package spectest_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/spec/spectest"
)

func TestCheckedTransportPreservesBothBodies(t *testing.T) {
	const endpoint = "https://example.test"
	const requestJSON = `{"grant_type":"api_key","api_key":"fixture"}`
	const responseJSON = `{"access_token":"fixture","token_type":"Bearer","expires_in":900}`

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint+"/v1/regions/global/auth/token", strings.NewReader(requestJSON))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	transport := spectest.CheckedTransport(t, endpoint, func(forwarded *http.Request) (*http.Response, error) {
		defer forwarded.Body.Close()
		body, err := io.ReadAll(forwarded.Body)
		if err != nil || string(body) != requestJSON {
			t.Fatalf("forwarded request = %s, %v", body, err)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(responseJSON)),
		}, nil
	}, nil)

	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != responseJSON {
		t.Fatalf("validated response = %s, %v", body, err)
	}
}

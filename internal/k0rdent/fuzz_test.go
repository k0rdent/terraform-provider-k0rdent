package k0rdent

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
)

func FuzzEndpoint(f *testing.F) {
	for _, raw := range []string{
		"https://api.k0rdent.example",
		"https://api.k0rdent.example/base",
		"http://127.0.0.1:8080",
		"http://localhost:8080",
		"http://LocalHost:8080",
		"http://localhost.:8080",
		"http://[::1]:8080",
		"",
		"api.k0rdent.example",
		"://api.k0rdent.example",
		"ftp://api.k0rdent.example",
		"https://",
		"http://api.k0rdent.example",
		"http://10.0.0.5",
		"http://localhost.example.com",
		"http://localhost..:8080",
	} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		u, err := checkEndpoint(raw)
		parsed, parseErr := url.Parse(raw)
		if accepted := err == nil; accepted != endpointRulesAllow(parsed, parseErr) {
			t.Fatalf("endpoint parser accepted %t, URL rules valid %t for %q: %v",
				accepted, endpointRulesAllow(parsed, parseErr), raw, err)
		}
		if err == nil {
			checkEndpointRoundTrip(t, raw, u)
		}
	})
}

func endpointRulesAllow(u *url.URL, err error) bool {
	if err != nil || u == nil || u.Host == "" || hasControlCharacter(u.Path) {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		return IsLoopbackHost(u.Hostname())
	default:
		return false
	}
}

func checkEndpointRoundTrip(t *testing.T, raw string, u *url.URL) {
	t.Helper()
	if u == nil || u.Host == "" {
		t.Fatalf("accepted endpoint %q returned %#v", raw, u)
	}
	if u.Scheme == "http" && !IsLoopbackHost(u.Hostname()) {
		t.Fatalf("accepted cleartext endpoint %q with non-loopback host %q", raw, u.Hostname())
	}
	again, err := checkEndpoint(u.String())
	if err != nil {
		t.Fatalf("formatted endpoint %q was rejected: %v", u, err)
	}
	if again.String() != u.String() {
		t.Fatalf("formatted endpoint %q became %q", u, again)
	}
}

func FuzzAPIErrorBody(f *testing.F) {
	for _, seed := range []struct {
		body string
		mint bool
	}{
		{`{"error":{"code":400,"message":"malformed request body","requestId":"req-400"}}`, false},
		{`{"error":{"code":403,"message":"denied","reason":"NON_INTERACTIVE_PRINCIPAL","requestId":"req-403"}}`, false},
		{`{"error":{"code":409,"message":"batch already in flight","details":[{"reason":"BATCH_IN_PROGRESS"}],"requestId":"req-409"}}`, false},
		{`{"error":{"details":[]},"message":"gateway message"}`, false},
		{`{"message":"You cannot consume this service"}`, false},
		{`{"message":"denied at the gateway","requestId":"gateway-body"}`, false},
		{``, false},
		{`<html><body>502 Bad Gateway</body></html>`, false},
		{`{"detail":"something else"}`, false},
		{`{"error":"invalid_grant"}`, false},
		{`{"error":{"code":500,`, false},
		{`{"error":"invalid_grant"}`, true},
		{`{"error":"temporarily_unavailable"}`, true},
		{`{"error":"unrecognized"}`, true},
	} {
		f.Add(seed.body, seed.mint)
	}
	f.Fuzz(func(t *testing.T, body string, mint bool) {
		operation := "getCluster"
		if mint {
			operation = mintTokenOperation
		}
		resp := &http.Response{
			StatusCode: http.StatusBadRequest,
			Status:     "400 Bad Request",
			Header:     http.Header{"Content-Type": {"application/json"}},
		}
		got := NewAPIErrorForOperation(resp, []byte(body), operation)
		checkAPIErrorEnvelope(t, got, body, mint)
		again := NewAPIErrorForOperation(resp, []byte(body), operation)
		if again.Envelope != got.Envelope || again.Code != got.Code || again.Message != got.Message ||
			again.Reason != got.Reason || again.RequestID != got.RequestID || string(again.Body) != string(got.Body) {
			t.Fatalf("decoding %q twice returned %#v and %#v", body, got, again)
		}
	})
}

func checkAPIErrorEnvelope(t *testing.T, got *APIError, body string, mint bool) {
	t.Helper()
	if got == nil {
		t.Fatal("NewAPIErrorForOperation returned nil")
	}
	if got.FromService() != (got.Envelope == EnvelopeContract) {
		t.Fatalf("FromService returned %t for envelope %q", got.FromService(), got.Envelope)
	}
	switch got.Envelope {
	case EnvelopeContract:
		checkAPIContractBody(t, body)
	case EnvelopeGateway:
		checkAPIGatewayBody(t, got, body)
	case EnvelopeOAuth:
		checkAPIOAuthBody(t, got, mint)
	case EnvelopeNone:
	default:
		t.Fatalf("unknown envelope %q", got.Envelope)
	}
	checkAPIErrorBodyRetention(t, got, body)
}

func checkAPIContractBody(t *testing.T, body string) {
	t.Helper()
	var decoded Error
	if err := json.Unmarshal([]byte(body), &decoded); err != nil {
		t.Fatalf("contract envelope came from invalid JSON %q: %v", body, err)
	}
}

func checkAPIGatewayBody(t *testing.T, got *APIError, body string) {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal([]byte(body), &decoded); err != nil {
		t.Fatalf("gateway envelope came from invalid JSON %q: %v", body, err)
	}
	message, ok := decoded["message"].(string)
	if !ok || message == "" || got.Message != message {
		t.Fatalf("gateway message %q does not match decoded message %q", got.Message, message)
	}
}

func checkAPIOAuthBody(t *testing.T, got *APIError, mint bool) {
	t.Helper()
	if !mint || !isOAuthTokenErrorCode(got.Reason) {
		t.Fatalf("OAuth envelope has reason %q with mint %t", got.Reason, mint)
	}
	if got.Body != nil {
		t.Fatalf("OAuth error retained body %q", got.Body)
	}
}

func checkAPIErrorBodyRetention(t *testing.T, got *APIError, body string) {
	t.Helper()
	if got.Envelope != EnvelopeOAuth && string(got.Body) != body {
		t.Fatalf("error body changed from %q to %q", body, got.Body)
	}
}

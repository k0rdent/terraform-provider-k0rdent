package k0rdent

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRequestAttemptsWithoutAnOperation(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	first := NextRequestAttempt(req)
	a := RequestAttemptFrom(first)
	if a.ID == "" || a.Number != 1 || first.Header.Get(ClientRequestIDHeader) != a.ID {
		t.Fatalf("first request attempt = %+v", a)
	}
	if b := RequestAttemptFrom(NextRequestAttempt(first)); b.ID != a.ID || b.Number != 2 {
		t.Fatalf("second request attempt = %+v, first = %+v", b, a)
	}
	if req.Header.Get(ClientRequestIDHeader) != "" || RequestAttemptFrom(req) != (RequestAttempt{}) {
		t.Fatal("stamping an attempt changed the original request")
	}
}

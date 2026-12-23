package provider

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestLogRetryAttempts(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	first := k0rdent.NextRequestAttempt(req)
	second := k0rdent.NextRequestAttempt(first)
	resp := &http.Response{StatusCode: http.StatusConflict, Request: second}
	resp.Header = http.Header{"X-Request-Id": {"server-id"}}
	id := first.Header.Get(k0rdent.ClientRequestIDHeader)

	t.Run("storage refused on the second send of its first raise", func(t *testing.T) {
		got := withRequestID(map[string]any{nameAttempt: 1}, resp, nil)
		if got["lifecycle_attempt"] != 1 || got["attempt"] != uint64(2) ||
			got["operation_id"] != id || got["request_id"] != "server-id" {
			t.Fatalf("storage retry fields = %v", got)
		}
	})

	t.Run("create schedules a second try after one send", func(t *testing.T) {
		got := withRequestID(map[string]any{nameAttempt: 2}, &http.Response{StatusCode: http.StatusConflict, Request: first}, nil)
		if got["lifecycle_attempt"] != 2 || got["attempt"] != uint64(1) {
			t.Fatalf("create retry fields = %v", got)
		}
	})

	t.Run("transport alone", func(t *testing.T) {
		got := withRequestID(map[string]any{}, resp, nil)
		if _, ok := got["lifecycle_attempt"]; ok || got["attempt"] != uint64(2) {
			t.Fatalf("transport retry fields = %v", got)
		}
	})

	t.Run("no recorded send", func(t *testing.T) {
		for _, answer := range []*http.Response{nil, {StatusCode: http.StatusConflict, Request: req}} {
			got := withRequestID(map[string]any{nameAttempt: 2}, answer, nil)
			_, hasAttempt := got["attempt"]
			_, hasID := got["operation_id"]
			if hasAttempt || hasID || got["lifecycle_attempt"] != 2 {
				t.Fatalf("untracked retry fields = %v", got)
			}
		}
	})
}

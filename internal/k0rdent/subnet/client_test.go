package subnet_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/subnet"
)

func TestDeleteSubnetKeepsTheScopedAnswerAndSendsOnce(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				calls.Add(1)
				if req.Method != http.MethodDelete || req.URL.Path != "/v1/regions/region/projects/project/networking/networks/fabric/subnets/tenant" {
					t.Errorf("delete request = %s %s", req.Method, req.URL.Path)
				}
				w.Header().Set("X-Request-Id", "subnet-delete")
				if status == http.StatusServiceUnavailable {
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Retry-After", "0")
				}
				w.WriteHeader(status)
				if status == http.StatusServiceUnavailable {
					if _, err := io.WriteString(w, `{"error":{"code":503,"message":"unavailable"}}`); err != nil {
						t.Errorf("write the refusal: %v", err)
					}
				}
			}))
			defer server.Close()
			wire, err := k0rdent.New(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			client := subnet.FromClient(wire, behavior.DefaultRetryPolicy())
			answer, err := client.DeleteSubnet(t.Context(), "region", "project", "fabric", "tenant")
			if calls.Load() != 1 || answer.HTTP == nil || answer.HTTP.StatusCode != status ||
				k0rdent.RequestIDFromHeader(answer.HTTP.Header) != "subnet-delete" {
				t.Fatalf("delete after %d calls returned %+v, %v", calls.Load(), answer, err)
			}
			if status == http.StatusNoContent {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			failure, ok := errors.AsType[*k0rdent.APIError](err)
			if !ok || failure.Operation != "deleteSubnet" || failure.StatusCode != status ||
				failure.RequestID != "subnet-delete" || len(answer.Body) == 0 {
				t.Fatalf("delete refusal = %v, body = %q", err, answer.Body)
			}
		})
	}
}

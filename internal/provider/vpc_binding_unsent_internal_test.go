package provider

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// A gateway can defer a POST before it reaches the platform. The first
// recheck still sees the planned VPC, but the last one stops the resend.
func TestBindingCreateReportsAnUnconfirmedPOST(t *testing.T) {
	t.Parallel()
	vpc := newWaitedForVPC(t)
	var deferred atomic.Bool
	var checks atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/vpcs/v1") && deferred.Load() && checks.Add(1) == 2 {
			vpc.mu.Lock()
			vpc.body["uid"] = anotherVPCUID
			vpc.mu.Unlock()
		}
		vpc.ServeHTTP(w, req)
	}))
	defer server.Close()
	base := testTransport(t)
	transport := retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/vpcs/v1") && deferred.CompareAndSwap(false, true) {
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Status:     "429 Too Many Requests",
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"message":"the gateway deferred the request"}`)),
				Request:    req,
			}, nil
		}
		return base.RoundTrip(req)
	})
	client, err := k0rdent.New(server.URL, k0rdent.WithTransport(noWaitRetry(transport)))
	if err != nil {
		t.Fatal(err)
	}
	meta := &Meta{Client: client, Region: "test", Project: "test", Wait: waitConfig{Timeout: time.Minute, Interval: time.Microsecond}}
	resp := runBindingCreateOnV1(t, withMeta(&vpcSecurityGroupsResource{}, meta))
	if !deferred.Load() || checks.Load() < 2 || len(vpc.sentIn) != 0 {
		t.Fatalf("gateway deferral %v, %d later reads, %d POSTs at the platform", deferred.Load(), checks.Load(), len(vpc.sentIn))
	}
	if !resp.Diagnostics.HasError() || !resp.State.Raw.IsNull() {
		t.Fatalf("want an error and no row, got %v and %v", resp.Diagnostics, resp.State.Raw)
	}
	said := diagText(resp.Diagnostics)
	containsAll(t, "the refusal", said, "The VPC changed while", "couldn't confirm whether", "plan again")
	if strings.Contains(said, "had sent the groups") {
		t.Errorf("the error claims the groups were sent:\n%s", said)
	}
}

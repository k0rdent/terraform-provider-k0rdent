package provider

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestClusterTakeoverShortKeepWithoutDate(t *testing.T) {
	t.Parallel()
	w := start(t, ownership.Cluster, ownership.NoRow, ownership.FailedCreate, ownership.TokenProof)
	endpoint, err := url.Parse(w.p.url)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(endpoint)
	proxy.ModifyResponse = func(resp *http.Response) error {
		resp.Header.Set("Date", "unavailable")
		return nil
	}
	server := httptest.NewServer(proxy)
	t.Cleanup(server.Close)
	w.p.url = server.URL
	w.window = 3 * time.Second
	w.createsWithin("1s")
	w.set(map[string]any{onCreateTimeoutAttribute: createTimeoutKeeps})
	first := w.step()
	if len(first.planErrs) != 0 || first.row == nil || !first.row.tainted || w.sent() != "" {
		t.Fatalf("first apply errors %q %q, row %v, writes %q", first.planErrs, first.applyErrs, first.row, w.sent())
	}
	containsAll(t, "apply warning", strings.Join(first.applyWarn, "\n"), waitedLonger)
	containsAll(t, "apply error", strings.Join(first.applyErrs, "\n"), "the next plan replaces it")
	w.keeps(w.uid)
	second := w.step()
	if second.failed() || second.row == nil || w.sent() != "delete, create" || w.liveUID() == w.uid {
		t.Fatalf("second apply errors %q %q, row present %t, writes %q", second.planErrs, second.applyErrs, second.row != nil, w.sent())
	}
	t.Log("the first apply waited out the recovery window and recorded a tainted row, then the next apply sent DELETE and POST")
}

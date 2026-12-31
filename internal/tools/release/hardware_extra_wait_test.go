package main

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestRequestedExtraTestsReportIncompleteHardwareRun(t *testing.T) {
	f := newSetsFixture(t)
	limit := changeExtraTestQuota(t, f)
	f.base.do["ACC_REAL_PIPELINE_NODE_POOL"] = `{"workers":{"node_count":1}}`
	if err := f.start(false); err != nil {
		t.Fatal(err)
	}
	f.calls()
	limit.Store(true)
	step := releaseStep{"tofu/1.13.11", testmatrix.PipelineSharedClusterTest}
	err := f.start(true)
	if !strings.Contains(f.report.String(), "  not run  "+stageName(step)) {
		t.Fatalf("%s did not wait for hardware:\n%s", stageName(step), f.report)
	}
	if calls := f.calls(); slices.Contains(calls, step) || !slices.ContainsFunc(calls, func(s releaseStep) bool { return s.Step == stepSweep }) {
		t.Errorf("expected a sweep and no call for %s, got %v", stageName(step), calls)
	}
	if err == nil || !strings.Contains(err.Error(), "EXTRA_CLI_TESTS=1") {
		t.Errorf("an extra run with cases still waiting returned %v", err)
	}
	proof := f.receipt()
	if slices.ContainsFunc(proof.Extra, func(row extraProofRow) bool { return row.releaseStep == step }) {
		t.Errorf("the extra receipt lists a result for %s", stageName(step))
	}
	limit.Store(false)
	if err := f.start(true); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.calls(), step) || len(f.receipt().Extra) != len(fixtureExtraSteps(t)) {
		t.Errorf("the retry did not finish the extra set after capacity was sufficient for the requested sizes")
	}
}

func changeExtraTestQuota(t *testing.T, f setsFixture) *atomic.Bool {
	t.Helper()
	upstream, err := url.Parse(f.base.do["K0RDENT_ENDPOINT"])
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	smaller := hardwareQuotaHTTP(t, "2")
	limited := new(atomic.Bool)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if limited.Load() && strings.HasSuffix(r.URL.Path, "/projects/project-a/quota") {
			smaller.ServeHTTP(w, r)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(api.Close)
	f.base.do["K0RDENT_ENDPOINT"] = api.URL
	return limited
}

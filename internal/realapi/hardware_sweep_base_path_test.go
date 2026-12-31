package realapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"
)

func TestSweepProxyRecordsCreateThroughAnEndpointBasePath(t *testing.T) {
	const base = "/gateway/v1/account"
	const collection = sweepTestScope + "/compute/clusters"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != base+collection {
			t.Errorf("forwarded path = %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, sweepCreateBody)
	}))
	defer upstream.Close()
	endpoint := upstream.URL + base
	for _, relay := range []bool{false, true} {
		t.Run(fmt.Sprintf("through relay %t", relay), func(t *testing.T) {
			checkBasePathSweep(t, endpoint, collection, relay)
		})
	}
}

func checkBasePathSweep(t *testing.T, endpoint, collection string, relay bool) {
	t.Helper()
	names := newSweepTestList(t, endpoint)
	target, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	if relay {
		proxy := httptest.NewServer(httputil.NewSingleHostReverseProxy(target))
		defer proxy.Close()
		target, err = url.Parse(proxy.URL)
		if err != nil {
			t.Fatal(err)
		}
	}
	const address = "127.0.0.1:1234"
	handler := sweepProxyHandler(address, target, sweepTestList(names, endpoint), func(err error) { t.Error(err) })
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "http://"+address+collection, nil))
	if resp.Code != http.StatusCreated || resp.Body.String() != sweepCreateBody {
		t.Fatalf("proxy returned %d and %q", resp.Code, resp.Body.String())
	}
	checkSweepCreates(t, names, endpoint, SweepObject{Kind: objectCluster, ID: "ours", UID: sweepTestUID, Region: "east", Project: "example"})
}

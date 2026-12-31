package realapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"testing"
)

func TestSweepRecorderRequiresTheChildEndpoint(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != sweepTestScope+"/compute/clusters" {
			t.Errorf("the platform received path %q", r.URL.Path)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, sweepCreateBody)
	}))
	defer upstream.Close()
	names := newSweepTestList(t, upstream.URL)
	key := envVar("ENDPOINT")
	cmd := exec.Command("unused")
	cmd.Env = []string{HardwareSweepNames + "=" + names, HardwareSweepRun + "=" + sweepTestRun, key + "=" + upstream.URL}
	stop, err := startSweepProxy(cmd, tfAction{operation: tfApply}, upstream.URL, func(err error) { t.Error(err) }, func(err error) { t.Error(err) })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	childEndpoint := sweepEnvValue(cmd.Env, key)
	u, err := url.Parse(childEndpoint)
	if err != nil {
		t.Fatal(err)
	}
	address := u.Scheme + "://" + u.Host
	checkStatus := func(base string, want int) {
		t.Helper()
		resp, err := sweepTestClient().Post(base+sweepTestScope+"/compute/clusters", "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("POST via the recorder returned %d, want %d", resp.StatusCode, want)
		}
	}
	checkStatus(address, http.StatusForbidden)
	checkSweepCreates(t, names, upstream.URL)
	checkStatus(childEndpoint, http.StatusCreated)
	checkSweepCreates(t, names, upstream.URL, SweepObject{Kind: "cluster", ID: "ours", UID: sweepTestUID, Region: "east", Project: "example"})
}

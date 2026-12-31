package realapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
)

func startSweepRegressionProxy(t *testing.T, upstream string) (string, string) {
	t.Helper()
	path := newSweepTestList(t, upstream)
	cmd := exec.Command("unused")
	cmd.Env = []string{HardwareSweepNames + "=" + path, HardwareSweepRun + "=" + sweepTestRun, envVar("ENDPOINT") + "=" + upstream}
	stop, err := startSweepProxy(cmd, tfAction{operation: tfApply}, upstream, func(err error) { t.Error(err) }, func(err error) { t.Error(err) })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return sweepEnvValue(cmd.Env, envVar("ENDPOINT")), path
}

func TestSweepProxyKeepsUnansweredCreateInInventory(t *testing.T) {
	t.Parallel()
	var committed atomic.Bool
	inventory := make(chan SweepList, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		binding := <-inventory
		list, err := ReadHardwareSweep(binding.Path, binding.Run, binding.Endpoint)
		if err != nil || len(list.Damaged) != 1 {
			t.Errorf("the create arrived before the inventory recorded it: %+v, %v", list, err)
		}
		committed.Store(true)
		dropConnection(w)
	}))
	t.Cleanup(upstream.Close)
	endpoint, path := startSweepRegressionProxy(t, upstream.URL)
	inventory <- sweepTestList(path, upstream.URL)
	const collection = sweepTestScope + "/compute/clusters"
	resp, err := upstream.Client().Post(endpoint+collection, "application/json", strings.NewReader(`{"id":"ours"}`))
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("the unanswered create got %s", resp.Status)
	}
	if !committed.Load() {
		t.Fatal("the fake never committed the create")
	}
	list, err := ReadHardwareSweep(path, sweepTestRun, upstream.URL)
	if err != nil || len(list.Made) != 0 || len(list.Damaged) != 1 ||
		!strings.Contains(list.Damaged[0], collection) {
		t.Fatalf("the lost answer should leave one unresolved create and no delete authority: %+v, %v", list, err)
	}
}

func TestSweepProxyRequiresTheRunEndpoint(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, sweepCreateBody)
	}))
	t.Cleanup(upstream.Close)
	endpoint, path := startSweepRegressionProxy(t, upstream.URL)
	parsed, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	const collection = sweepTestScope + "/compute/clusters"
	send := func(address string, want int) {
		t.Helper()
		resp, err := upstream.Client().Post(address+collection, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("recorder replied %d, want %d", resp.StatusCode, want)
		}
	}
	send(parsed.Scheme+"://"+parsed.Host, http.StatusForbidden)
	if calls.Load() != 0 {
		t.Errorf("a request without the run endpoint reached the API")
	}
	send(endpoint, http.StatusCreated)
	checkSweepCreates(t, path, upstream.URL, SweepObject{Kind: "cluster", ID: "ours", UID: sweepTestUID, Region: "east", Project: "example"})
}

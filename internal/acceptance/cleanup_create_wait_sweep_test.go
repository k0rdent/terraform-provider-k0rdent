package acceptance

import (
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

// The final sweep and the one that starts a resumed run meet whatever an
// interrupted step was still creating.
func TestSweepWaitsForACreate(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"cluster", "instance group"} {
		for _, tc := range []struct {
			name, endpoint string
			state          string
			recorded       bool
			settles        time.Duration
			deletedAfter   time.Duration // or negative, when it has to be left
		}{
			{"already settled", "https://api.example.com", "creating", true, 0, 0},
			{"settles late", "https://api.example.com", "creating", true, 2 * time.Hour, 2 * time.Hour},
			{"never settles", "https://api.example.com", "creating", true, 100 * time.Hour, -1},
			{"never settles, by hand", "https://api.example.com", "creating", false, 100 * time.Hour, -1},
			{"missing state", "https://api.example.com", "", true, 100 * time.Hour, -1},
			{"unrecognized state", "https://api.example.com", "reconciling", true, 100 * time.Hour, -1},
			{"on this machine", "http://127.0.0.1:8080", "creating", false, 100 * time.Hour, 0},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					sweepWhileCreating(t, kind, tc.endpoint, tc.state, tc.recorded, tc.settles, tc.deletedAfter)
				})
			})
		}
	}
}

func sweepWhileCreating(t *testing.T, kind, endpoint, state string, recorded bool, settles, deletedAfter time.Duration) {
	t.Helper()
	start, deleted := time.Now(), time.Duration(-1)
	client, err := k0rdent.New(endpoint, k0rdent.WithBearerToken("fixture"), k0rdent.WithTransport(capacityRoundTrip(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, `{"id":"`+sweptID+`","uid":"`+sweptUID+`"}`
		switch {
		case r.Method == http.MethodDelete:
			deleted, status, body = time.Since(start), http.StatusNoContent, ""
		case r.Method != http.MethodGet:
			t.Errorf("the sweep sent %s %s", r.Method, r.URL.Path)
		case deleted >= 0:
			status, body = http.StatusNotFound, sweepNotFound
		default:
			observed := state
			if time.Since(start) >= settles {
				observed = "failed"
			}
			if observed != "" {
				body = strings.TrimSuffix(body, "}") + `,"state":"` + observed + `"}`
			}
		}
		return &http.Response{StatusCode: status, Request: r, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	o := realapi.SweepObject{Kind: kind, Region: sweptRegion, Project: sweptProject, ID: sweptID, UID: sweptUID}
	run := &sweepRun{meta: &provider.Meta{Client: client, Endpoint: endpoint}, region: sweptRegion}
	if recorded {
		run.names, run.made = map[string]bool{kind + "\t" + sweptID: true}, map[realapi.SweepObject]bool{o: true}
	}
	run.meta.Wait.Timeout, run.meta.Wait.Interval = 5*time.Hour, time.Minute
	err = run.sweepOne(t.Context(), o)
	if deletedAfter < 0 {
		if deleted >= 0 || !errors.Is(err, errLeftCreating) || !strings.Contains(err.Error(), sweptID) || time.Since(start) > cleanupCreateLimit+time.Minute {
			t.Errorf("deleted after %s, and returned %v after %s. Want it named and left after %s", deleted, err, time.Since(start), cleanupCreateLimit)
		}
		return
	}
	if err != nil || deleted < deletedAfter || deleted > deletedAfter+time.Minute {
		t.Errorf("deleted after %s with %v, want %s", deleted, err, deletedAfter)
	}
}

func TestSweepRetriesHardwareDeleteAfterAnUpdateFails(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const endpoint = "https://api.example.com"
		steps := []pipelineCleanupStep{
			{method: http.MethodGet, status: http.StatusOK, body: `{"state":"active"}`},
			{method: http.MethodDelete, status: http.StatusConflict},
			{method: http.MethodGet, status: http.StatusOK, body: `{"state":"updating","operation":{"executionId":"scale"}}`},
			{method: http.MethodGet, status: http.StatusOK, body: `{"state":"failed","operation":{"executionId":"scale"}}`},
			{method: http.MethodDelete, status: http.StatusNoContent},
			{method: http.MethodGet, status: http.StatusNotFound, body: sweepNotFound},
		}
		client, err := k0rdent.New(endpoint, k0rdent.WithBearerToken("fixture"), k0rdent.WithTransport(capacityRoundTrip(func(r *http.Request) (*http.Response, error) {
			if len(steps) == 0 || r.Method != steps[0].method {
				t.Fatalf("unexpected sweep request: %s %s", r.Method, r.URL.Path)
			}
			step := steps[0]
			steps = steps[1:]
			return &http.Response{StatusCode: step.status, Request: r, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(step.body))}, nil
		})))
		if err != nil {
			t.Fatal(err)
		}
		run := &sweepRun{meta: &provider.Meta{Client: client, Endpoint: endpoint}}
		run.meta.Wait.Timeout, run.meta.Wait.Interval = time.Hour, time.Minute
		o := realapi.SweepObject{Kind: "cluster", Region: sweptRegion, Project: sweptProject, ID: sweptID}
		if err := run.sweepOne(t.Context(), o); err != nil || len(steps) != 0 {
			t.Errorf("sweep finished with %v and %d requests left", err, len(steps))
		}
	})
}

// full/ makes hosts beside its cluster, and they hold servers too.
func TestUpgradeLeavesHostsThatAreStillCreating(t *testing.T) {
	t.Setenv("UPGRADE_REAL", "1")
	t.Setenv("ACC_REAL_PIPELINE_WAIT_SECONDS", "1")
	t.Setenv(provider.EnvVar("ENDPOINT"), "https://upgrade.example")
	oldHTTP, oldPause := harnessHTTP, landscapePause
	t.Cleanup(func() { harnessHTTP, landscapePause = oldHTTP, oldPause })
	landscapePause = time.Second
	up := upgradeRun{landscape: landscapeHardware, vars: func(string) tfvars {
		return tfvars{Values: map[string]any{"prefix": "up", "region": "east", "project": "demo"}}
	}}
	var read []string
	harnessHTTP = &http.Client{Transport: capacityRoundTrip(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, `{"access_token":"fixture","expires_in":900,"token_type":"Bearer"}`
		if r.Method == http.MethodGet {
			read = append(read, strings.TrimPrefix(r.URL.Path, "/v1/regions/east/projects/demo/compute/"))
			status, body = http.StatusNotFound, pipelineNotFound
			if strings.HasSuffix(r.URL.Path, "/instance-groups/up-walkthrough-hosts") {
				status, body = http.StatusOK, cleanupCreating.body
			}
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": {"application/json"}}}, nil
	})}
	if err := up.settleLeftover(t, "full-everything"); !errors.Is(err, errLeftCreating) || !strings.Contains(err.Error(), "up-walkthrough-hosts") {
		t.Errorf("hosts still creating: %v, want them named and left", err)
	}
	if want := []string{"clusters/up-walkthrough", "instance-groups/up-walkthrough-hosts"}; !slices.Equal(read, want) {
		t.Errorf("read %v, want %v", read, want)
	}
	read = nil
	if err := up.settleLeftover(t, changedWalkthrough); err != nil || len(read) != 1 {
		t.Errorf("cluster/ has no hosts: %v after reading %v", err, read)
	}
}

func TestUpgradeRechecksClusterWhileHostsSettle(t *testing.T) {
	t.Setenv("UPGRADE_REAL", "1")
	t.Setenv("ACC_REAL_PIPELINE_WAIT_SECONDS", "4")
	t.Setenv(provider.EnvVar("ENDPOINT"), "https://upgrade.example")
	oldHTTP, oldPause := harnessHTTP, landscapePause
	t.Cleanup(func() { harnessHTTP, landscapePause = oldHTTP, oldPause })
	landscapePause = time.Second
	up := upgradeRun{landscape: landscapeHardware, vars: func(string) tfvars {
		return tfvars{Values: map[string]any{"prefix": "up", "region": "east", "project": "demo"}}
	}}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		harnessHTTP = &http.Client{Transport: capacityRoundTrip(func(r *http.Request) (*http.Response, error) {
			var body string
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1/regions/global/auth/token":
				body = `{"access_token":"fixture","expires_in":900,"token_type":"Bearer"}`
			case r.Method == http.MethodGet && r.URL.Path == up.clusterPath():
				body = `{"uid":"cluster","state":"active"}`
				if time.Since(start) >= time.Second {
					body = `{"uid":"cluster","state":"updating"}`
				}
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/instance-groups/up-walkthrough-hosts"):
				body = `{"uid":"hosts","state":"creating"}`
				if time.Since(start) >= time.Second {
					body = `{"uid":"hosts","state":"active"}`
				}
			default:
				t.Fatalf("unexpected upgrade request: %s %s", r.Method, r.URL.Path)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		err := up.settleLeftover(t, "full-everything")
		if !errors.Is(err, errLeftCreating) || !strings.Contains(err.Error(), "up-walkthrough (UID cluster") {
			t.Errorf("the cleanup returned %v, want the cluster named and left", err)
		}
	})
}

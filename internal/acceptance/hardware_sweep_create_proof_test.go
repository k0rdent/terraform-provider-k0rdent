package acceptance

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func TestHardwareSweepFindsAHiddenClusterByCreateToken(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	for _, tc := range []struct {
		name, token, region string
		before              bool
		wantDeletes         int32
	}{
		{"matching token", "run-attempt", sweptRegion, false, 1},
		{"different token", "other-attempt", sweptRegion, false, 0},
		{"before the run", "run-attempt", sweptRegion, true, 0},
		{"missing token", "", sweptRegion, false, 0},
		{"outside the requested region", "run-attempt", "another", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			traceHiddenCluster(t, tc.token, tc.region, tc.before, tc.wantDeletes)
		})
	}
}

func traceHiddenCluster(t *testing.T, token, region string, before bool, wantDeletes int32) {
	t.Helper()
	const collection = "/v1/regions/test/projects/example/compute/clusters"
	const id = "acc-hidden-cluster"
	const path = collection + "/" + id
	var deletes atomic.Int32
	var replaced atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.Method + " " + req.URL.Path {
		case "POST " + collection:
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
		case "POST " + sweepWireToken:
			fmt.Fprint(w, `{"access_token":"fixture","expires_in":3600,"token_type":"Bearer"}`)
		case "GET " + path:
			switch {
			case replaced.Load():
				fmt.Fprintf(w, `{"id":%q,"uid":%q,"state":"active","tags":{%q:%q}}`, id, foreignUID, createTokenKey, token)
			case deletes.Load() != 0:
				answerCluster(t, w, "", "")
			default:
				fmt.Fprintf(w, `{"id":%q,"uid":%q,"state":"active","tags":{%q:%q}}`, id, sweptUID, createTokenKey, token)
			}
		case "DELETE " + path:
			deletes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			fmt.Fprint(w, emptySweepLists)
		}
	}))
	defer server.Close()
	setListlessSweepEnv(t, server.URL)
	t.Setenv("K0RDENT_REGION", sweptRegion)
	t.Setenv("K0RDENT_PROJECT", sweptProject)
	t.Setenv("K0RDENT_POLL_INTERVAL", "1ms")
	t.Setenv("K0RDENT_OPERATION_TIMEOUT", "1s")
	list := startSweepList(t, server.URL)
	if before {
		old := realapi.SweepObject{Kind: "cluster", ID: id, UID: sweptUID, Region: sweptRegion, Project: sweptProject}
		if err := realapi.RecordSweepBefore(sweepFixtureBinding(list), old); err != nil {
			t.Fatal(err)
		}
	}
	recorder := newPipelineRecorder(t, server.URL)
	body := fmt.Sprintf(`{"id":%q,"tags":{%q:"run-attempt"}}`, id, createTokenKey)
	resp, err := server.Client().Post(recorder.endpoint+collection, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("lost create answered %d, want 502", resp.StatusCode)
	}
	sweepErr := runSweepers(region)
	if deletes.Load() != wantDeletes || wantDeletes > 0 && sweepErr != nil {
		t.Fatalf("sweep after the lost answer sent %d deletes, want %d: %v", deletes.Load(), wantDeletes, sweepErr)
	}

	if region != sweptRegion {
		if sweepErr == nil || !strings.Contains(sweepErr.Error(), "still there") {
			t.Fatalf("the sweep did not report the proven object outside its delete region: %v", sweepErr)
		}
		if err := runSweepers(sweptRegion); err != nil || deletes.Load() != 1 {
			t.Fatalf("sweeping the object's region sent %d deletes, want one: %v", deletes.Load(), err)
		}
		return
	}
	if wantDeletes == 0 && (sweepErr == nil || !strings.Contains(sweepErr.Error(), "no confirmed answer")) {
		t.Fatalf("the sweep did not report the unresolved create: %v", sweepErr)
	}
	if wantDeletes == 1 {
		replaced.Store(true)
		if err := runSweepers(sweptRegion); err != nil || deletes.Load() != 1 {
			t.Fatalf("repeated sweep sent %d deletes, want the original delete only: %v", deletes.Load(), err)
		}
	}
}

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

const (
	resumedClusterCollection = "/v1/regions/" + sweptRegion + "/projects/" + sweptProject + "/compute/clusters"
	resumedClusterID         = "acc-resumed-cluster"
	resumedClusterPath       = resumedClusterCollection + "/" + resumedClusterID
	resumedCreateToken       = "resumed-attempt"
)

type resumedSweepCluster struct {
	uid, token, state string
}

func (c resumedSweepCluster) write(w http.ResponseWriter) {
	fmt.Fprintf(w, `{"id":%q,"uid":%q,"state":%q,"tags":{%q:%q}}`, resumedClusterID, c.uid, c.state, createTokenKey, c.token)
}

func TestHardwareSweepResumesAfterALostCreateAtAReusedAddress(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	for _, tc := range []struct {
		name, token, state string
		before             bool
	}{
		{"matching token", resumedCreateToken, "active", false},
		{"different token", "foreign-attempt", "active", false},
		{"present before the run", resumedCreateToken, "active", true},
		{"still creating", resumedCreateToken, "creating", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := resumedSweepCluster{uid: foreignUID, token: tc.token, state: tc.state}
			traceResumedSweepCreate(t, cluster, tc.before)
		})
	}
}

func traceResumedSweepCreate(t *testing.T, next resumedSweepCluster, before bool) {
	t.Helper()
	var live atomic.Pointer[resumedSweepCluster]
	var deletes atomic.Int32
	var dropAnswer atomic.Bool
	old := resumedSweepCluster{uid: sweptUID, token: "first-attempt", state: "active"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.Method + " " + req.URL.Path {
		case "POST " + resumedClusterCollection:
			if dropAnswer.Load() {
				live.Store(&next)
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_ = conn.Close()
				return
			}
			live.Store(&old)
			w.WriteHeader(http.StatusCreated)
			old.write(w)
		case "POST " + sweepWireToken:
			fmt.Fprint(w, `{"access_token":"fixture","expires_in":3600,"token_type":"Bearer"}`)
		case "GET " + resumedClusterPath:
			if cluster := live.Load(); cluster != nil {
				cluster.write(w)
			} else {
				answerCluster(t, w, "", "")
			}
		case "DELETE " + resumedClusterPath:
			deletes.Add(1)
			live.Store(nil)
			w.WriteHeader(http.StatusNoContent)
		default:
			fmt.Fprint(w, emptySweepLists)
		}
	}))
	t.Cleanup(server.Close)
	// The mapped loopback address reaches the fixture through the hardware wait path.
	platformURL := strings.Replace(server.URL, "127.0.0.1", "[::ffff:127.0.0.1]", 1)
	setSweepWireEnv(t, platformURL)
	t.Setenv("K0RDENT_OPERATION_TIMEOUT", "1s")
	binding := sweepFixtureBinding(startSweepList(t, platformURL))
	recorder := newPipelineRecorder(t, platformURL)
	if before {
		live.Store(&next)
		object := realapi.SweepObject{Kind: "cluster", ID: resumedClusterID, UID: next.uid, Region: sweptRegion, Project: sweptProject}
		if err := realapi.RecordSweepBefore(binding, object); err != nil {
			t.Fatal(err)
		}
	} else {
		postResumedSweepCreate(t, server.Client(), recorder.endpoint, old.token, http.StatusCreated)
		if err := runSweepers(sweptRegion); err != nil || deletes.Load() != 1 || live.Load() != nil {
			t.Fatalf("first sweep sent %d deletes, want one and the first UID gone: %v", deletes.Load(), err)
		}
	}
	dropAnswer.Store(true)
	postResumedSweepCreate(t, server.Client(), recorder.endpoint, resumedCreateToken, http.StatusBadGateway)
	deletes.Store(0)
	err := runSweepers(sweptRegion)
	switch {
	case before || next.token != resumedCreateToken:
		if deletes.Load() != 0 || live.Load() != &next || err == nil || !strings.Contains(err.Error(), "no confirmed answer") {
			t.Fatalf("sweep sent %d deletes, want zero and the create left unresolved: %v", deletes.Load(), err)
		}
	case next.state == "creating":
		if deletes.Load() != 0 || live.Load() != &next || err == nil || !strings.Contains(err.Error(), "still there") || strings.Contains(err.Error(), "no confirmed answer") {
			t.Fatalf("sweep sent %d deletes, want zero and the recovered UID left creating: %v", deletes.Load(), err)
		}
		live.Store(&resumedSweepCluster{uid: next.uid, token: next.token, state: "active"})
		if retryErr := runSweepers(sweptRegion); retryErr != nil || deletes.Load() != 1 || live.Load() != nil {
			t.Fatalf("sweep after creation sent %d deletes, want one and the recovered UID gone: %v", deletes.Load(), retryErr)
		}
	default:
		if err != nil || deletes.Load() != 1 || live.Load() != nil {
			t.Fatalf("resumed sweep sent %d deletes, want one and the new UID gone: %v", deletes.Load(), err)
		}
	}
}

func postResumedSweepCreate(t *testing.T, client *http.Client, endpoint, token string, want int) {
	t.Helper()
	body := fmt.Sprintf(`{"id":%q,"tags":{%q:%q}}`, resumedClusterID, createTokenKey, token)
	resp, err := client.Post(endpoint+resumedClusterCollection, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != want {
		t.Fatalf("create answered %d, want %d", resp.StatusCode, want)
	}
}

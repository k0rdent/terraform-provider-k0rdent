package acceptance

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func TestHardwareSweepCannotProveWhoMadeAHiddenObjectAfterALostAnswer(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	for _, caseName := range []string{"our create committed", "a different create committed"} {
		t.Run(caseName, func(t *testing.T) {
			traceLostSweepAnswer(t, caseName == "our create committed")
		})
	}
}

func traceLostSweepAnswer(t *testing.T, ours bool) {
	t.Helper()
	const collection = "/v1/regions/test/projects/example/networking/networks"
	const id = "acc-lost-answer"
	const path = collection + "/" + id
	const ownCreate, otherCreate = 1, 2
	var creator atomic.Int32
	var exactReads, deletes atomic.Int32
	if !ours {
		creator.Store(otherCreate)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST " + collection:
			creator.CompareAndSwap(0, ownCreate)
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
		case "POST " + sweepWireToken:
			fmt.Fprint(w, `{"access_token":"fixture","expires_in":3600,"token_type":"Bearer"}`)
		case "GET " + path:
			exactReads.Add(1)
			if creator.Load() == 0 {
				http.NotFound(w, r)
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":%q,"uid":%q,"state":"active"}`, id, sweptUID)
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
	list := startSweepList(t, server.URL)
	if err := realapi.RecordHardwareName(sweepFixtureBinding(list), "network", id); err != nil {
		t.Fatal(err)
	}

	recorder := newPipelineRecorder(t, server.URL)
	answer, err := server.Client().Post(recorder.endpoint+collection, "application/json", strings.NewReader(`{"id":"acc-lost-answer"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = answer.Body.Close()
	if answer.StatusCode != http.StatusBadGateway {
		t.Fatalf("create returned HTTP %d, want 502", answer.StatusCode)
	}
	if owned := creator.Load() == ownCreate; owned != ours {
		t.Fatalf("fixture says we created the network = %t, want %t", owned, ours)
	}
	sweepErr := runSweepers(sweptRegion)
	t.Logf("POST lost its answer. Sweep returned %v after %d exact reads and %d deletes", sweepErr, exactReads.Load(), deletes.Load())
	if sweepErr == nil || !strings.Contains(sweepErr.Error(), "no confirmed answer") {
		t.Fatalf("the sweep did not report the tokenless create: %v", sweepErr)
	}
	if deletes.Load() != 0 {
		t.Fatalf("sweep deleted %d objects without a create UID", deletes.Load())
	}
	resp, err := server.Client().Get(server.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if want := fmt.Sprintf(`{"id":%q,"uid":%q,"state":"active"}`, id, sweptUID); err != nil || resp.StatusCode != http.StatusOK || string(body) != want {
		t.Fatalf("exact GET returned HTTP %d and %q: %v", resp.StatusCode, body, err)
	}
	t.Logf("Exact GET returned HTTP %d and %s", resp.StatusCode, body)
}

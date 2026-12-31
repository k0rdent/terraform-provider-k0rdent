package realapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLateStoreRejectsTheOperatorMountTarget(t *testing.T) {
	t.Parallel()
	const wire = `{"etag":"2","exportLocations":[
		{"server":"10.0.0.9","path":"/a","preferred":true},
		{"server":"10.0.0.10","path":"/admin","adminOnly":true}
	]}`
	var store lateStore
	if err := json.Unmarshal([]byte(wire), &store); err != nil {
		t.Fatal(err)
	}
	land := lateLandscape()
	land.store = func(context.Context, string) (lateStore, error) { return store, nil }
	before := lateObject(lateStoreIs, attrs{"preferred_export_location": nil})
	for _, test := range []struct {
		name, server, path string
		want               verdict
	}{
		{"preferred tenant export", "10.0.0.9", "/a", right},
		{"operator export", "10.0.0.10", "/admin", wrong},
	} {
		t.Run(test.name, func(t *testing.T) {
			after := lateObject(lateStoreIs, attrs{"preferred_export_location": attrs{"server": test.server, "path": test.path}})
			r := driftOf("file_store", before, after)
			got, said := (lateValues{land: land}).drift(t.Context(), r)
			if got != test.want || !strings.Contains(said, "preferred_export_location") {
				t.Errorf("late preferred export returned %d, want %d: %s", got, test.want, said)
			}
		})
	}
}

func TestLateReadCanUseTheSettlementDeadline(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/regions/global/auth/token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"access_token":"fixture","token_type":"Bearer","expires_in":900}`)
	})
	mux.HandleFunc("GET /v1/regions/east/projects/demo/compute/clusters/one", func(w http.ResponseWriter, req *http.Request) {
		if sleep(req.Context(), 31*time.Second) != nil {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"uid":"cluster-uid","state":"active"}`)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	hw := hwRun{endpoint: server.URL, region: "east", project: "demo", clientID: "fixture", secret: "fixture"}
	land, err := hw.lateReads(nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	row, err := land.cluster(ctx, "one")
	if err != nil || row.State != "active" || row.UID != "cluster-uid" {
		t.Fatalf("a healthy read within the settlement window returned %+v, %v", row, err)
	}
}

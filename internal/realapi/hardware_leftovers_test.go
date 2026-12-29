package realapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// landscape supplies the responses for the handover and final check.
type landscape struct {
	clusters  string
	headroom  int
	fileStore bool
	mints     *int
}

func (l landscape) run(t *testing.T) *hwRun {
	t.Helper()
	t.Setenv("REAL_API_ORGANIZATION_ID", "org-demo")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		const project = "/v1/regions/local/projects/demo/"
		keys := map[string]string{"compute/instance-groups": "instanceGroups", "compute/instances": "instances", "networking/networks": "networks",
			"networking/vpcs": "vpcs", "networking/security-groups": "securityGroups", "storage/file-stores": "fileStores"}
		path, inProject := strings.CutPrefix(r.URL.Path, project)
		if l.mints != nil && strings.HasSuffix(r.URL.Path, "/auth/token") {
			*l.mints++
		}
		switch {
		case !inProject:
			_, _ = fmt.Fprint(w, preflightLayoutReply(r.URL.Path, "", l.headroom))
		case path == "compute/clusters":
			_, _ = fmt.Fprintf(w, `{"clusters":[%s]}`, l.clusters)
		case keys[path] != "":
			_, _ = fmt.Fprintf(w, `{%q:[],"totalCount":0}`, keys[path])
		case path == "storage/file-stores/tf-derived" && l.fileStore:
			_, _ = fmt.Fprint(w, `{"id":"tf-derived"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, `{"error":{"code":404,"message":"not found"}}`)
		}
	}))
	t.Cleanup(server.Close)
	return &hwRun{endpoint: server.URL, clientID: "id", secret: "secret", region: "local", project: "demo", id: "rapi-hw-1", claim: true}
}

// A file store's ID doesn't start with the run's, so a list by name misses it.
func TestNothingLeftReadsEachObjectByID(t *testing.T) {
	t.Setenv("REAL_API_LEFTOVER_WAIT", "1")
	for _, left := range []bool{false, true} {
		hw := landscape{headroom: 3, fileStore: left}.run(t)
		hw.made = []madeObject{{objectFileStore, "", "tf-derived"}, {objectSubnet, "n", "n-nodes"}, {objectVPC, "", "vpc-1"}, {objectPeering, "vpc-1", "p"}}
		if byName, unread := hw.landscapeLeft(); len(byName)+len(unread) != 0 {
			t.Fatalf("the lists already show %v %v, so this case shows nothing", byName, unread)
		}
		err := (&workerCluster{walkthroughRun: walkthroughRun{hw: hw}}).nothingLeft(t.Context())
		if (err != nil) != left || left && !strings.Contains(err.Error(), "file store tf-derived") {
			t.Errorf("file store left %t: %v", left, err)
		}
	}
}

// The gateway's own 404 says nothing about the object.
func TestOnlyTheServiceSaysAnObjectIsGone(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/auth/token") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"access_token":"fixture","token_type":"Bearer","expires_in":900}`)
			return
		}
		http.Error(w, `{"message":"no Route matched with those values"}`, http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	hw := &hwRun{endpoint: server.URL, clientID: "id", secret: "secret", region: "local", project: "demo", made: []madeObject{{objectNetwork, "", "n"}}}
	if left, unread := hw.stillThere(t.Context()); len(left) != 0 || len(unread) != 1 {
		t.Errorf("left %v, unread %v, want one that can't be read", left, unread)
	}
}

func TestRoomNeedsQuotaAndFreeServers(t *testing.T) {
	const deleting = `{"id":"rapi-hw-1-walkthrough","state":"deleting","nodePools":[{"id":"cp","nodeCount":1},{"id":"workers","nodeCount":1}]}`
	free := func(n int64) func(context.Context) (int64, error) {
		return func(context.Context) (int64, error) { return n, nil }
	}
	for _, tc := range []struct {
		name string
		land landscape
		free func(context.Context) (int64, error)
		want string
	}{
		{"room", landscape{headroom: 2}, free(2), ""},
		{"quota still charged", landscape{headroom: 1}, free(9), "quota has room for 1"},
		{"no free server", landscape{headroom: 3}, free(1), "1 free servers"},
		{"this run still holds two", landscape{clusters: deleting, headroom: 12}, free(9), "still holds 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hw := tc.land.run(t)
			FreeServers = tc.free
			t.Cleanup(func() { FreeServers = nil })
			_, err := hw.room(t.Context(), 2)
			if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want %q", err, tc.want)
			}
		})
	}
}

// The waits read every few seconds, and the platform limits how often a token
// is minted.
func TestWaitsShareOneToken(t *testing.T) {
	mints := 0
	hw := landscape{headroom: 3, mints: &mints}.run(t)
	hw.made = []madeObject{{objectNetwork, "", "n"}}
	for range 3 {
		if _, err := hw.room(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
		hw.landscapeLeft()
		hw.stillThere(t.Context())
	}
	if mints != 1 {
		t.Errorf("three rounds of reads minted %d tokens, want 1", mints)
	}
}

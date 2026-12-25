package fake

import (
	"net/http"
	"testing"
)

// The platform keeps a change whose render failed, settles the object
// `failed`, and takes the next write.
func TestRenderFailsOnceThenRepairs(t *testing.T) {
	s := newState()
	const id = "g-" + renderFailsOnce
	read := func() string {
		t.Helper()
		var state any
		for range 2 * (settleAfter + 1) {
			_, body := call(t, s.getSecurityGroup, http.MethodGet, id, "")
			state = body["state"]
		}
		return state.(string)
	}
	if code, out := call(t, s.createSecurityGroup, http.MethodPost, "", `{"id":"`+id+`"}`); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	if got := read(); got != "active" {
		t.Fatalf("created group reads %s, want active", got)
	}
	for i, want := range []string{"failed", "active", "active"} {
		if code, out := call(t, s.updateSecurityGroup, http.MethodPatch, id, `{"rules":{"ingress":[],"egress":[]}}`); code != http.StatusOK {
			t.Fatalf("patch %d: %d %v", i+1, code, out)
		}
		if got := read(); got != want {
			t.Errorf("after patch %d the group reads %s, want %s", i+1, got, want)
		}
	}
}

func TestFileStoreRevokeFailsOnceThenRepairs(t *testing.T) {
	s := newState()
	settled := func() map[string]any {
		t.Helper()
		var body map[string]any
		for range 4 * (settleAfter + 2) {
			_, body = call(t, s.getFileStore, http.MethodGet, "fs", "")
		}
		return body
	}
	if code, out := call(t, s.createFileStore, http.MethodPost, "", `{"id":"fs","displayName":"`+revokeFailsOnceMarker+
		`","shareType":"general","capacityGiB":10,"consumers":[{"ref":"10.0.0.1"}]}`); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	before := settled()
	if code, out := call(t, s.updateFileStore, http.MethodPatch, "fs", `{"consumers":[]}`); code != http.StatusOK {
		t.Fatalf("revoke: %d %v", code, out)
	}
	stuck := settled()
	statuses := listOf(t, stuck["consumerStatus"])
	if len(statuses) != 1 || object(t, statuses[0])["state"] != "deleting" || stuck["reconciling"] != true ||
		stuck["stateReason"] != nil || storeOperation(t, stuck)["status"] != "failed" || stuck["etag"] == before["etag"] {
		t.Fatalf("after the failed revoke: %v", stuck)
	}
	if code, out := call(t, s.updateFileStore, http.MethodPatch, "fs", `{"capacityGiB":10}`); code != http.StatusOK {
		t.Fatalf("repair: %d %v", code, out)
	}
	done := settled()
	if done["consumerStatus"] != nil || done["reconciling"] != false || storeOperation(t, done)["status"] != "succeeded" {
		t.Errorf("after the repair: %v", done)
	}
}

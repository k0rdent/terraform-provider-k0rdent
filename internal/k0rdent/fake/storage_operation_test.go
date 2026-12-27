package fake

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFileStoreCreateExposesItsOperationUntilItSettles(t *testing.T) {
	s := newState()
	s.kindStorageExports = true
	code, created := in(t, s.createFileStore, http.MethodPost, "r", "p", nil,
		`{"id":"fs","shareType":"general","capacityGiB":10}`)
	if code != http.StatusCreated {
		t.Fatalf("create status %d, want 201: %v", code, created)
	}
	if _, present := created["consumerStatus"]; present {
		t.Fatalf("store without consumers reported consumerStatus: %v", created)
	}
	if created["state"] != "creating" {
		t.Fatalf("create state = %v, want creating", created["state"])
	}
	start := storeOperation(t, created)
	if start["status"] != "running" || start["executionId"] == nil || start["executionId"] == "" ||
		start["startedAt"] == nil || start["startedAt"] == "" {
		t.Fatalf("create operation: %v", start)
	}
	if _, present := start["completedAt"]; present {
		t.Fatalf("still-running create has a completion time: %v", start)
	}

	sawCreating := false
	for range settleAfter + 2 {
		code, body := call(t, s.getFileStore, http.MethodGet, "fs", "")
		if code != http.StatusOK {
			t.Fatalf("get status %d, want 200: %v", code, body)
		}
		if _, present := body["consumerStatus"]; present {
			t.Fatalf("store without consumers reported consumerStatus on read: %v", body)
		}
		if body["state"] != "creating" && body["state"] != "active" {
			t.Fatalf("unexpected state during create: %v", body["state"])
		}
		if body["state"] != "active" {
			running := storeOperation(t, body)
			if running["status"] != "running" || running["executionId"] != start["executionId"] ||
				running["startedAt"] != start["startedAt"] {
				t.Fatalf("creating read operation: %v, start: %v", running, start)
			}
			if _, present := running["completedAt"]; present {
				t.Fatalf("creating read has a completion time: %v", running)
			}
			sawCreating = true
			continue
		}
		if !sawCreating {
			t.Fatal("file store settled before a creating read")
		}
		checkFileStoreExports(t, body)
		settled := storeOperation(t, body)
		if settled["status"] != "succeeded" || settled["executionId"] != start["executionId"] ||
			settled["startedAt"] != start["startedAt"] || settled["completedAt"] == "" || settled["completedAt"] == nil {
			t.Fatalf("settled create operation: %v, start: %v", settled, start)
		}
		return
	}
	t.Fatal("file store did not reach active")
}

func TestFileStoreOperationWaitsForInitialGrants(t *testing.T) {
	s := newState()
	createFileStoreWithGroupGrant(t, s, "g")
	var body map[string]any
	for range settleAfter + 2 {
		_, body = call(t, s.getFileStore, http.MethodGet, "fs", "")
		if body["state"] == "active" {
			break
		}
	}
	if body["state"] != "active" {
		t.Fatalf("file store did not become active: %v", body)
	}
	grant := object(t, listOf(t, body["consumerStatus"])[0])
	if grant["state"] != "creating" {
		t.Fatalf("initial grant = %v, want still creating so this test can check the operation", grant)
	}
	operation := storeOperation(t, body)
	if operation["status"] != "running" {
		t.Errorf("active store with a creating grant has operation %v, want running", operation)
	}
	if completed, present := operation["completedAt"]; present {
		t.Errorf("active store with a creating grant has completedAt %v", completed)
	}
}

func TestFileStoreOperationReportsFailedInitialGrant(t *testing.T) {
	s := newState()
	createFileStoreWithGroupGrant(t, s, consumerUngrantableMarker)
	var body map[string]any
	var grant map[string]any
	for range 4 * settleAfter {
		_, body = call(t, s.getFileStore, http.MethodGet, "fs", "")
		grant = object(t, listOf(t, body["consumerStatus"])[0])
		if grant["state"] == "failed" {
			break
		}
	}
	if grant["state"] != "failed" || grant["stateReason"] != "GROUP_NO_LONGER_GRANTABLE" {
		t.Fatalf("initial grant = %v, want failed with GROUP_NO_LONGER_GRANTABLE", grant)
	}
	operation := storeOperation(t, body)
	if operation["status"] != "failed" || operation["completedAt"] == nil || operation["completedAt"] == "" {
		t.Errorf("failed initial grant left operation %v, want failed with completedAt", operation)
	}
}

func TestReviewFileStoreInitialGrantSurvivesPatch(t *testing.T) {
	s := newState()
	createFileStoreWithGroupGrant(t, s, consumerUngrantableMarker)
	for range settleAfter + 2 {
		_, body := call(t, s.getFileStore, http.MethodGet, "fs", "")
		if body["state"] == "active" {
			break
		}
	}
	code, out := in(t, s.updateFileStore, http.MethodPatch, "r", "p", map[string]string{"id": "fs"}, `{"consumers":[]}`)
	if code != http.StatusOK {
		t.Fatalf("patch initial consumers: %d %v", code, out)
	}
	var operation map[string]any
	for range 4 * settleAfter {
		_, body := call(t, s.getFileStore, http.MethodGet, "fs", "")
		operation = storeOperation(t, body)
		if operation["status"] != "running" {
			break
		}
	}
	if operation["status"] != "failed" {
		t.Errorf("create operation after removing the pending initial grant = %v, want failed", operation)
	}
}

func TestReviewFileStoreCreateReason(t *testing.T) {
	s := newState()
	createFileStoreWithGroupGrant(t, s, consumerUngrantableMarker)
	var operation map[string]any
	for range 4 * settleAfter {
		_, body := call(t, s.getFileStore, http.MethodGet, "fs", "")
		operation = storeOperation(t, body)
		if operation["status"] != "running" {
			break
		}
	}
	if operation["status"] != "failed" {
		t.Fatalf("create operation = %v, want failed", operation)
	}
	if reason, present := operation["reason"]; present {
		t.Errorf("operation.reason = %v, want no operation reason; the cause belongs on consumerStatus", reason)
	}
}

func createFileStoreWithGroupGrant(t *testing.T, s *state, groupID string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.SetPathValue("region", "r")
	req.SetPathValue("project", "p")
	o := s.in(req)
	o.groups[at{id: groupID}] = &instanceGroup{id: groupID, uid: uidFor(o.scope, "instance_group", groupID), state: "active",
		pools: map[string]int32{"workers": 1}, held: map[string]int32{"workers": 1}}
	consumer := `"consumers":[{"type":"instanceGroup","ref":"` + groupID + `","network":{"type":"ethernet"}}]`
	if code, out := in(t, s.createFileStore, http.MethodPost, "r", "p", nil,
		`{"id":"fs","shareType":"general","capacityGiB":10,`+consumer+`}`); code != http.StatusCreated {
		t.Fatalf("create store: %d %v", code, out)
	}
}

func storeOperation(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	operation, ok := body["operation"].(map[string]any)
	if !ok {
		t.Fatalf("missing file store operation in %v", body)
	}
	return operation
}

func checkFileStoreExports(t *testing.T, body map[string]any) {
	t.Helper()
	rows, ok := body["exportLocations"].([]any)
	if !ok || len(rows) != 1 {
		t.Fatalf("kind mock file store export locations: %v, want one tenant export", body["exportLocations"])
	}
	row, ok := rows[0].(map[string]any)
	if !ok || row["preferred"] != true || row["protocol"] != "nfs" {
		t.Fatalf("kind mock file store export: %v, want the preferred NFS location", rows[0])
	}
	if row["options"] != nil || row["adminOnly"] != nil {
		t.Errorf("kind mock file store export reported detailed fixture fields: %v", row)
	}
}

func TestFileStoreFakeKeepsBothExportsForAcceptance(t *testing.T) {
	fs := fakeFileStore{id: "fs", state: "active"}
	rows := fs.exportLocations(false)
	if len(rows) != 2 {
		t.Fatalf("acceptance exports = %v, want the preferred and operator exports", rows)
	}
	if !rows[0].Preferred || rows[0].Options != "vers=4.1,hard" || !rows[1].AdminOnly {
		t.Errorf("acceptance exports = %v, want the tenant mount options and an operator-only export", rows)
	}
}

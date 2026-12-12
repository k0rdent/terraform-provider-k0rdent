package fake

import (
	"net/http"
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

package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// The first edit after recovery must use the version observed at settlement,
// even when no refresh runs between the two applies.
func TestFileStoreEditAfterResume(t *testing.T) {
	platform := &slowPlatform{t: t, id: "fs1", body: fileStoreBody("creating")}
	fallback := platform.handler()
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch {
			fallback.ServeHTTP(w, r)
			return
		}
		writes.Add(1)
		var edit struct{ Etag, Description string }
		if err := json.NewDecoder(r.Body).Decode(&edit); err != nil || edit.Etag != "e2" || edit.Description != "after resume" {
			t.Errorf("edit = %+v, decode error = %v, want version e2 and the new description", edit, err)
			writeTestError(t, w, http.StatusConflict, "unexpected edit")
			return
		}
		platform.mu.Lock()
		platform.body["etag"], platform.body["description"] = "e3", edit.Description
		platform.mu.Unlock()
		writeJSON(w, map[string]any{"id": "fs1"})
	}))
	t.Cleanup(server.Close)
	run := newProtocolRun(t, server.URL, fileStoreResourceSuffix, fileStorePlan(nil), nil)
	first := interruptedCreate(run, platform)
	if !r3Marker(t, first.private) {
		t.Fatal("create did not leave a recovery marker")
	}
	refreshed, private := run.read(first.state, first.private)
	resume := run.plan(refreshed, private)
	platform.setField("etag", "e2")
	platform.settle()
	ready := run.apply(context.Background(), refreshed, resume)
	if errs := diagnosticErrors(ready.diags); len(errs) > 0 || r3Marker(t, ready.private) || writes.Load() != 0 {
		t.Fatalf("resume sent %d edits and returned %v", writes.Load(), errs)
	}
	run.config = withValues(t, run.config, map[string]tftypes.Value{"description": str("after resume")})
	edited := run.apply(context.Background(), ready.state, run.plan(ready.state, ready.private))
	if errs := diagnosticErrors(edited.diags); len(errs) > 0 || writes.Load() != 1 {
		t.Fatalf("edit sent %d writes and returned %v", writes.Load(), errs)
	}
	if got := stringFromState(t, edited.state, "etag"); got == nil || *got != "e3" {
		t.Error("edit did not save the new version e3")
	}
}

//go:build unix

package acceptance

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestAccFirstReleaseRow_InstanceGroupTaintedDeleteProof(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it edits state and records provider requests")
	const name = "first-release-group-delete-proof"
	path, address := scopedAPIPath("/compute/instance-groups")(name), instanceGroupAddr
	run := newCLIRun(t)
	run.destroyOnCleanup()
	run.write(instanceGroupConfig(name, 1))
	run.must("apply", "-auto-approve")
	uid := run.holds(address, path)
	firstReleaseAttributes(t, run, address)
	run.must("taint", address)
	mustSay(t, "tainted plan", run.must("plan", "-refresh=false"), "is tainted")

	dir := t.TempDir()
	run.addEnv("TF_LOG_SDK_PROTO_DATA_DIR", dir)
	deletes := countRequests(t, http.MethodDelete, path)
	run.step("tainted apply without a refresh", 1, refreshNeeded, "apply", "-refresh=false", "-auto-approve")
	deletes(0)
	var retainedUID string
	if err := json.Unmarshal(run.privateState(address)["uid"], &retainedUID); err != nil || retainedUID != uid {
		t.Fatalf("refused apply should keep the recorded UID %q, got %q: %v", uid, retainedUID, err)
	}
	if live := fakeUID(t, path); live != uid {
		t.Fatalf("apply left UID %q, want %q", live, uid)
	}
	files, err := filepath.Glob(filepath.Join(dir, "*_ApplyResourceChange_Request_PlannedPrivate*"))
	if err != nil || len(files) != 1 {
		t.Fatalf("want one apply RPC for the delete, got %v: %v", files, err)
	}
	private, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if got := privateText(t, private, "uid"); got != "" {
		t.Fatalf("tainted delete received the old private UID %q", got)
	}
	t.Log("The v0.1.0 row saved the UID in private data. The tainted delete request omitted that UID. The provider refused before DELETE and Terraform kept the row and its UID.")

	run.replacesOnce(address, path, "apply", "-auto-approve")
	t.Log("With refresh enabled the same apply replaced the original group.")
}

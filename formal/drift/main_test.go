package main

import "testing"

func TestLifecycleReplayFilesAreHashedWhole(t *testing.T) {
	t.Chdir("../..")
	hashes, err := fileHashes()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"internal/provider/cluster_destroy_replay_internal_test.go",
		"internal/provider/group_scale_replay_internal_test.go",
	} {
		body, err := readRepoFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if hashes[path] != digest(body) {
			t.Errorf("%s has no whole-file fingerprint", path)
		}
	}
}

// TestTheModelsMatchTheCode fails when a model, the code it maps or a replay
// test changed after the hashes in formal/drift-lock.json were reviewed. It
// needs no TLC, so it runs wherever go test does. After reviewing a change,
// refresh the hashes with go run ./formal/drift -write.
func TestTheModelsMatchTheCode(t *testing.T) {
	t.Chdir("../..")
	if err := check(false); err != nil {
		t.Fatal(err)
	}
}

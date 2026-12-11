package main

import "testing"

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

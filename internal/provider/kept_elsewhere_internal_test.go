package provider

import (
	"strings"
	"testing"
)

// TestKeptElsewhereAdvice covers two kinds of resource that can't get an object
// of their own by a new `id` alone.
func TestKeptElsewhereAdvice(t *testing.T) {
	t.Parallel()
	const ownID = "Give this resource its own `id`"
	occupant := createLookup{uid: "uid-1", token: "other"}
	for name, c := range map[string]struct{ text, want string }{
		"a peering direction that is taken": {vpcPeeringDirection{localVPC: "a", remoteVPC: "b"}.recoveryAdvice("p", "uid-1", "", false),
			"Only one address can manage this direction."},
		"the same with another token": {vpcPeeringDirection{localVPC: "a", remoteVPC: "b"}.recoveryAdvice("p", "uid-1", "other", true),
			"Only one address can manage this direction."},
		"adopt_only": {notOursAdvice(nameCluster, createKey{id: "c", adoptOnly: true}, occupant),
			"needs another `id` and no `adopt_only`"},
	} {
		if !strings.Contains(c.text, c.want) || strings.Contains(c.text, ownID) {
			t.Errorf("%s: want %q and not %q in:\n%s", name, c.want, ownID, c.text)
		}
	}
	// The apply doesn't take this one over. Once it's told to, the plan says it.
	if text := notOursAdvice(nameCluster, createKey{id: "c"}, occupant); !strings.Contains(text, "The apply can delete the cluster") {
		t.Errorf("a plain cluster doesn't name the delete at another address:\n%s", text)
	}
	if text := movedAdvice(nameCluster, false); !strings.Contains(text, ownID) {
		t.Errorf("a takeover doesn't say %q:\n%s", ownID, text)
	}
}

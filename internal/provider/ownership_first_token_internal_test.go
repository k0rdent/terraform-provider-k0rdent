package provider

import (
	"strings"
	"testing"
)

// v0.1.0 state has no recorded token. The first one an operation reads is the
// one every later read and retry of that operation must show.
func TestTheFirstTokenReadStaysFixed(t *testing.T) {
	t.Parallel()
	target := clusterTarget{region: "r", project: "p"}
	for name, tc := range map[string]struct{ first, second string }{
		"another token":          {"first", "second"},
		"a token after none":     {"", "second"},
		"no token after a token": {"first", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pin := heldPin(t.Context(), memPrivate{}, target, "n", "u")
			for range 2 {
				if err := pin.matchTags(proofFor(tc.first, "")); err != nil {
					t.Fatalf("the first token was refused: %v", err)
				}
			}
			if err := pin.matchTags(proofFor(tc.second, "")); err == nil || !strings.Contains(err.Error(), "create token changed") {
				t.Errorf("a later read with another token gave %v, want a refusal", err)
			}
			if err := pin.matchTags(proofFor(tc.first, "")); err != nil {
				t.Errorf("the refused read replaced the first token: %v", err)
			}
		})
	}
}

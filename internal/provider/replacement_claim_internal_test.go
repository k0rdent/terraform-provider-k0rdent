package provider

import (
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

func TestClaimedByReplacementSkipsOnlyTheClaimedObject(t *testing.T) {
	var none *replacementClaims
	var ds diag.Diagnostics
	if claimedByReplacement(none, &ds, nameNetwork, "n", func() (string, bool) {
		t.Fatal("a delete without a claim read the object")
		return "", true
	}) {
		t.Fatal("a provider without claims skipped a delete")
	}

	claims := &replacementClaims{}
	if claimedByReplacement(claims, &ds, nameNetwork, "n", func() (string, bool) {
		t.Fatal("a delete before any claim read the object")
		return "", true
	}) {
		t.Fatal("a delete before any claim was skipped")
	}

	claims.remember("uid-claimed")
	claims.remember("")
	for _, tc := range []struct {
		uid  string
		skip bool
	}{{"uid-claimed", true}, {"uid-other", false}, {"", false}} {
		var ds diag.Diagnostics
		if got := claimedByReplacement(claims, &ds, nameNetwork, "n", func() (string, bool) { return tc.uid, true }); got != tc.skip {
			t.Errorf("uid %q: skipped = %v, want %v", tc.uid, got, tc.skip)
		}
		if tc.skip != (len(ds) == 1 && strings.Contains(ds[0].Summary(), "The replacement adopted the same network")) {
			t.Errorf("uid %q: diagnostics %v", tc.uid, ds)
		}
	}
}

func TestClaimedByReplacementFailsClosedWhenTheReadFails(t *testing.T) {
	claims := &replacementClaims{}
	claims.remember("uid-claimed")
	var ds diag.Diagnostics
	if !claimedByReplacement(claims, &ds, nameNetwork, "n", func() (string, bool) { return "", false }) {
		t.Fatal("a delete went ahead though its identity read failed")
	}
	if !ds.HasError() || !strings.Contains(ds[0].Summary(), "Could not confirm the network's identity") ||
		!strings.Contains(ds[0].Detail(), "sent no delete") {
		t.Fatalf("diagnostics = %v, want the identity error", ds)
	}
}

func TestConvergingCreateRemembersOnlyClaims(t *testing.T) {
	claims := &replacementClaims{}
	found := createLookup{found: true, token: "t", uid: "uid-old"}
	c := convergingCreate{key: createKey{id: "n", token: "t", durableToken: true}, kind: nameNetwork, claims: claims}
	if outcome, made, ds := c.claim(&diag.Diagnostics{}, "n", found, "answered 409", createAnswer{}); outcome != createDone || made.uid != "uid-old" || ds.HasError() {
		t.Fatalf("claim = %v %+v %v", outcome, made, ds)
	}
	if held, _ := claims.holds(func() (string, bool) { return "uid-old", true }); !held {
		t.Fatal("a claim was not remembered")
	}

	other := convergingCreate{key: createKey{id: "n", token: "mine", durableToken: true}, kind: nameNetwork, claims: &replacementClaims{}}
	if outcome, _, _ := other.claim(&diag.Diagnostics{}, "n", found, "answered 409", createAnswer{}); outcome != createFailed {
		t.Fatalf("a mismatched token claimed the object: %v", outcome)
	}
	if held, _ := other.claims.holds(func() (string, bool) { return "uid-old", true }); held {
		t.Fatal("a refused claim was remembered")
	}
}

package fake

import (
	"net/http"
	"testing"
)

// v1.3.3 accepts a PATCH on a `failed` security group and applies the whole
// group again, so the name that made the create fail doesn't fail the update.
func TestAPatchRepairsAFailedSecurityGroup(t *testing.T) {
	s := newState()
	path := map[string]string{"id": "f"}
	settled := func() any {
		var got map[string]any
		for range settleAfter + 2 {
			_, got = in(t, s.getSecurityGroup, http.MethodGet, "r", "p", path, "")
		}
		return got["state"]
	}
	in(t, s.createSecurityGroup, http.MethodPost, "r", "p", nil, `{"id":"f","displayName":"`+settlesFailed+`"}`)
	if got := settled(); got != "failed" {
		t.Fatalf("the created group is %v, want failed", got)
	}
	code, out := in(t, s.updateSecurityGroup, http.MethodPatch, "r", "p", path, `{"description":"again"}`)
	if code != http.StatusOK || out["state"] != "updating" {
		t.Fatalf("PATCH: %d %v, want 200 and updating", code, out)
	}
	if got := settled(); got != "active" {
		t.Errorf("the repaired group is %v, want active", got)
	}
}

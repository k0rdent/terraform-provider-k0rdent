package fake

import (
	"fmt"
	"net/http"
	"testing"
)

func TestInstanceGroupReleaseMovesUpdatedAt(t *testing.T) {
	s := newState()
	if code, got := in(t, s.createInstanceGroup, http.MethodPost, "r", "p", nil, groupSized(2)); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, got)
	}
	settle := func() map[string]any {
		t.Helper()
		for range 3 * settleAfter {
			if got := readGroup(t, s); got["state"] == "active" {
				return got
			}
		}
		t.Fatal("the group never settled")
		return nil
	}
	counts := func(group map[string]any) string {
		t.Helper()
		pool := onlyPool(t, group)
		return fmt.Sprint(pool["desiredCount"], pool["readyCount"], pool["notReadyCount"])
	}
	created := settle()
	if again := readGroup(t, s); again["updatedAt"] != created["updatedAt"] {
		t.Fatal("a settled group's updatedAt moved with nothing done to it")
	}
	var hosts []string
	for _, in := range s.scopes[scope{"r", "p"}].allInstances() {
		hosts = append(hosts, in.id)
	}
	named := fmt.Sprintf(`["%s","%s"]`, hosts[0], hosts[1])
	if code, got := call(t, s.scaleInstanceGroup, http.MethodPost, "g", `{"instancesToDelete":`+named+`}`); code != http.StatusConflict {
		t.Fatalf("releasing running hosts: %d %v, want a 409", code, got)
	}
	if code, got := call(t, s.deprovisionInstances, http.MethodPost, "g", `{"instances":`+named+`}`); code != http.StatusAccepted {
		t.Fatalf("deprovision: %d %v", code, got)
	}
	idle := settle()
	if idle["updatedAt"] == created["updatedAt"] || counts(idle) != "2 0 2" {
		t.Fatalf("deprovisioned: updatedAt %v, counts %s", idle["updatedAt"], counts(idle))
	}
	if code, got := call(t, s.deprovisionInstances, http.MethodPost, "g", `{"instances":`+named+`}`); code != http.StatusConflict {
		t.Fatalf("a repeated deprovision: %d %v, want a 409", code, got)
	}
	if code, got := call(t, s.scaleInstanceGroup, http.MethodPost, "g", `{"instancesToDelete":`+named+`}`); code != http.StatusOK || counts(got) != "0 0 2" {
		t.Fatalf("release: %d %v", code, got)
	}
	emptied := settle()
	if counts(emptied) != "0 0 0" {
		t.Fatalf("released: counts %s", counts(emptied))
	}
	rechecked := readGroup(t, s)
	if rechecked["updatedAt"] == emptied["updatedAt"] || readGroup(t, s)["updatedAt"] != rechecked["updatedAt"] {
		t.Fatal("an emptied pool must move the settled group's updatedAt exactly once more")
	}
	if code, _ := call(t, s.getInstance, http.MethodGet, hosts[0], ""); code != http.StatusGone {
		t.Fatalf("a released host reads %d, want 410", code)
	}
}

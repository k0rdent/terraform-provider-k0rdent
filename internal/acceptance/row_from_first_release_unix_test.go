//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

const refreshNeeded = "This resource needs a refresh before it's replaced"

// TestAccFirstReleaseRow_TaintedNeedsARefresh checks a tainted v0.1.0 row. Core
// omits private data during planning and deletion, so without refresh the
// provider can't check the saved UID and must skip the delete.
func TestAccFirstReleaseRow_TaintedNeedsARefresh(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it edits state")
	for _, k := range rowKinds() {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			name := dashed("first-taint", k.name)
			c, uid := k.leftByFirstRelease(t, name)
			c.must("taint", k.address())
			c.step("apply", 1, refreshNeeded, "apply", "-auto-approve", withoutRefresh)
			if got := fakeUID(t, k.path(name)); got != uid {
				t.Fatalf("the object has UID %q now, want %q", got, uid)
			}
			c.step("apply with a refresh", 0, tookTheObject, "apply", "-auto-approve")
			c.step("the next plan", 0, "No changes", "plan", "-detailed-exitcode")
			c.must("destroy", "-auto-approve")
		})
	}
}

// v0.1.0 recorded the UID of an object that something else has replaced since.
func TestAccFirstReleaseRow_ReplacedObjectIsLeftAlone(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it replaces the object outside Terraform")
	k := rowKinds()[2]
	apply := []string{"apply", "-auto-approve", withoutRefresh}
	for _, tc := range []struct {
		name, label string
		taint       bool
		args        []string
		code        int
		says        string
	}{
		{"tainted", "before", true, apply, 1, refreshNeeded},
		{"tainted and renamed", "renamed", true, apply, 1, refreshNeeded},
		{"changed", "after", false, apply, 1, "found another object under that ID"},
		{"replaced", "before", false, append([]string{"apply", "-replace=" + k.address()}, apply[1:]...), 1, "is another security group now"},
		{"destroyed", "before", false, []string{"destroy", "-auto-approve", withoutRefresh}, 0, "is another security group now"},
		{"changed after a refresh", "after", false, []string{"apply", "-auto-approve"}, 1, "is another security group now"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := dashed("first-replaced", tc.name)
			path := k.path(name)
			c := newCLIRun(t)
			c.write(k.config(name, "before"))
			c.must("apply", "-auto-approve")
			firstReleaseAttributes(t, c, k.address())
			if status, body, err := callFake(http.MethodDelete, path); err != nil || status >= 300 {
				t.Fatalf("deleting it outside Terraform: %d %s %v", status, body, err)
			}
			awaitFakeGone(t, path)
			if err := postFake(strings.TrimSuffix(path, "/"+name), fmt.Sprintf(`{"id": %q}`, name)); err != nil {
				t.Fatal(err)
			}
			awaitFakeState(t, path, "active")
			theirs := fakeUID(t, path)
			t.Cleanup(func() {
				if status, body, err := callFake(http.MethodDelete, path); err != nil || status >= 300 {
					t.Errorf("cleanup: %d %s %v", status, body, err)
				}
				awaitFakeGone(t, path)
			})
			if tc.taint {
				c.must("taint", k.address())
			}
			if tc.label == "renamed" {
				c.write(k.config(name+"-b", "before"))
			} else {
				c.write(k.config(name, tc.label))
			}
			for range 2 {
				c.step(tc.name, tc.code, tc.says, tc.args...)
				if got := fakeUID(t, path); got != theirs {
					t.Fatalf("the other object has UID %q now, want %q", got, theirs)
				}
				if tc.code == 0 {
					break
				}
				tc.says = ""
			}
		})
	}
}

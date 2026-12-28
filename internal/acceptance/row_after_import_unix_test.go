//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// `terraform import` of anything saves every row in this version's form. That
// mustn't change what a row from v0.1.0 may do.
func TestAccFirstReleaseRow_AfterAnUnrelatedImport(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it edits state and replaces the object outside Terraform")
	k := rowKinds()[2]
	noRefresh := [][]string{{"apply", "-auto-approve", withoutRefresh}}
	saved := [][]string{{"plan", "-out=saved.tfplan", withoutRefresh}, {"apply", "saved.tfplan"}}
	taint := []string{"taint", k.address()}
	destroy := [][]string{{"destroy", "-auto-approve", "-target=" + k.address()}}
	for _, tc := range []struct {
		name      string
		healthy   bool
		recreated bool
		steps     [][]string
		code      int
		says      string
		gone      bool
	}{
		{"healthy recreated taint", true, true, append([][]string{taint}, noRefresh...), 1, refreshNeeded, false},
		{"healthy recreated taint saved", true, true, append([][]string{taint}, saved...), 1, refreshNeeded, false},
		{"healthy recreated change", true, true, noRefresh, 1, "found another object under that ID", false},
		{"healthy recreated destroy", true, true, destroy, 0, "", false},
		{"healthy taint", true, false, append([][]string{taint}, noRefresh...), 1, refreshNeeded, false},
		{"healthy change", true, false, noRefresh, 0, "", false},
		{"healthy destroy", true, false, destroy, 0, "", true},
		{"cut taint", false, false, append([][]string{taint}, noRefresh...), 1, refreshNeeded, false},
		{"cut change", false, false, noRefresh, 0, tookTheObject, false},
		{"cut saved change", false, false, saved, 0, tookTheObject, false},
		{"cut destroy", false, false, destroy, 0, tookTheObject, true},
		// The recorded fields can't distinguish the live object from the original, so
		// the provider can only warn.
		{"cut recreated destroy", false, true, destroy, 0, tookTheObject, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := dashed("after-import", tc.name)
			path, other := k.path(name), name+"-other"
			collection := strings.TrimSuffix(path, "/"+name)
			c := newCLIRun(t)
			c.write(k.config(name, "before"))
			c.must("apply", "-auto-approve")
			firstReleaseToken(t, path)
			awaitFakeState(t, path, "active")
			firstReleaseAttributes(t, c, k.address())
			if !tc.healthy {
				firstReleaseRow(t, c, k.address())
			}
			if tc.recreated {
				if status, body, err := callFake(http.MethodDelete, path); err != nil || status >= 300 {
					t.Fatalf("deleting it outside Terraform: %d %s %v", status, body, err)
				}
				awaitFakeGone(t, path)
				if err := postFake(collection, fmt.Sprintf(`{"id": %q}`, name)); err != nil {
					t.Fatal(err)
				}
				awaitFakeState(t, path, "active")
			}
			uid := fakeUID(t, path)
			if err := postFake(collection, fmt.Sprintf(`{"id": %q}`, other)); err != nil {
				t.Fatal(err)
			}
			c.write(k.config(name, "after") + formatted("resource \""+k.typeName+"\" \"other\" {\n  id = \""+other+"\"\n}\n"))
			c.must("import", k.typeName+".other", other)
			for i, step := range tc.steps {
				if i < len(tc.steps)-1 {
					c.must(step...)
					continue
				}
				c.step(tc.name, tc.code, tc.says, step...)
			}
			if tc.gone {
				awaitFakeGone(t, path)
			} else if got := fakeUID(t, path); got != uid {
				t.Fatalf("the object has UID %q now, want %q", got, uid)
			}
			if !tc.recreated {
				c.must("apply", "-auto-approve")
				c.step("the next plan", 0, "No changes", "plan", "-detailed-exitcode")
			}
			// The refused rows of a recreated object leave with state.
			c.must("destroy", "-auto-approve")
			if tc.recreated && !tc.gone {
				if got := fakeUID(t, path); got != uid {
					t.Fatalf("the destroy left UID %q, want %q", got, uid)
				}
				if status, body, err := callFake(http.MethodDelete, path); err != nil || status >= 300 {
					t.Fatalf("cleanup: %d %s %v", status, body, err)
				}
				awaitFakeGone(t, path)
			}
		})
	}
}

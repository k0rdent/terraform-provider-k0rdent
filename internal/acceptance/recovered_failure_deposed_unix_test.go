//go:build unix

package acceptance

import (
	"net/http"
	"path"
	"strings"
	"testing"
)

// A saved create_before_destroy plan replaces an object because its create
// failed. If the object recovers before the apply, the new one is made and the
// old one stays, in state too. A new plan or a destroy then deletes it. One that
// stays failed is replaced as planned.
func TestAccCreateBeforeDestroy_LeavesAFailedCreateThatRecovered(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		untaint, stays bool
		next           []string
	}{
		"apply":             {next: []string{"apply"}},
		"destroy":           {next: []string{"destroy"}},
		"saved-state":       {next: []string{"destroy", "-refresh=false"}},
		"kept-apply":        {untaint: true, next: []string{"apply"}},
		"kept-destroy":      {untaint: true, next: []string{"destroy"}},
		"kept-saved-state":  {untaint: true, next: []string{"destroy", "-refresh=false"}},
		"still-failed":      {stays: true},
		"kept-still-failed": {untaint: true, stays: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			failingKinds(t, "acc-cf-"+name, func(t *testing.T, c *cliRun, k taintedKind) {
				recovers := recoversLater(t, c, k.path)
				uid := failsToCreate(t, c, k)
				if tc.untaint {
					c.must("untaint", k.address())
				}
				id := path.Base(k.path)
				config := strings.Replace(k.config, createFails, "plain", 1)
				config = strings.Replace(config, `"`+id+`"`, `"`+id+`-b"`, 1)
				c.write(inLast(config, "  allow_replace = true\n  lifecycle {\n    create_before_destroy = true\n  }\n"))
				c.must("plan", "-out=saved.tfplan")
				deletes := countRequests(t, http.MethodDelete, k.path)
				if tc.stays {
					c.must("apply", "saved.tfplan")
					deletes(1)
					c.must("destroy", "-auto-approve")
					return
				}
				recovers()
				c.step("apply after the recovery", 1, "changed since the plan", "apply", "saved.tfplan")
				deletes(0)
				if rows := c.rowsAt(k.address()); len(rows) != 2 || fakeUID(t, k.path) != uid {
					t.Fatalf("state holds %+v, want the new object and the old one with uid %s", rows, uid)
				}
				c.must(append(tc.next, "-auto-approve")...)
				deletes(1)
				c.must("destroy", "-auto-approve")
				requireNoManagedState(t, c)
			})
		})
	}
}

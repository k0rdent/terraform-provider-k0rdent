//go:build unix

package acceptance

import (
	"strings"
	"testing"
)

// TestAccAddressDelete_StoppedReplacementWithoutRefresh applies a plan made with
// `-refresh=false` after a stopped create_before_destroy replacement. The old
// copy goes, and the object stays with the new row.
func TestAccAddressDelete_StoppedReplacementWithoutRefresh(t *testing.T) {
	fakeOnly(t, "it resumes a stopped replacement against the fake")
	t.Parallel()
	for _, mode := range []string{"saved-serial", "saved", "oneshot-serial", "oneshot",
		"refresh-only-saved-serial", "refresh-only-oneshot"} {
		for _, tc := range orderedRowKinds("acc-addr-nr-" + mode) {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				r := stopOrderedReplacement(t, tc, "acc-addr-nr-"+mode+"-"+tc.name)
				address := tc.resource + ".test"
				opts := []string{"-refresh=false"}
				if strings.HasSuffix(mode, "serial") {
					opts = append(opts, serialRows)
				}
				if strings.HasPrefix(mode, "refresh-only") {
					r.c.must("apply", "-refresh-only", "-auto-approve", serialRows)
				}
				var out string
				var code int
				if strings.Contains(mode, "saved") {
					plan := r.c.must(append([]string{"plan", "-out=nr.tfplan"}, opts...)...)
					out, code = r.c.runCode("apply", "nr.tfplan")
					out = plan + "\napply:\n" + out
				} else {
					out, code = r.c.runCode(append([]string{"apply", "-auto-approve"}, opts...)...)
				}
				if r.deletes() != 0 {
					t.Fatalf("the apply after the stopped replacement sent a DELETE (exit %d):\n%s", code, out)
				}
				r.requireKept()
				r.requireBoundUID(address, r.uid)
				t.Logf("apply exited %d, sent no DELETE, and %s keeps UID %s", code, address, r.uid)
			})
		}
	}
}

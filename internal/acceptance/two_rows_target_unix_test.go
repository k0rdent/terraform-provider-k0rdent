//go:build unix

package acceptance

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

const sharedGoesWarning = "Warning: This plan deletes an object that two addresses hold"

// TestAccTwoRows_TargetedDestroy destroys one of two addresses for an object
// while it depends on the other. Terraform refreshes both, and then plans that
// delete alone. The plan has to say that the other address loses the object, and
// its advice has to keep it.
func TestAccTwoRows_TargetedDestroy(t *testing.T) {
	fakeOnly(t, "it holds one object at two addresses")
	t.Parallel()
	// An import leaves no mark that says which address is the later one. The
	// import of the other kinds changes their row, and that plan is refused.
	imports := []string{networkType, projectType, fileStoreType, securityGroupType}
	for _, how := range []string{"takeover", "import", "earlier-refresh"} {
		for _, tc := range orderedRowKinds("acc-row-target-" + how) {
			if how == "import" && !slices.Contains(imports, tc.resource) || how == "takeover" && tc.resource == webhookType {
				continue // The takeover changed the webhook's secret, so its plan is refused.
			}
			t.Run(tc.name+"/"+how, func(t *testing.T) {
				t.Parallel()
				r, alone, second := holdTwice(t, tc, "acc-row-target-"+how+"-"+tc.name)
				a, b := tc.resource+".a", tc.resource+".b"
				writeFile(t, r.mainFile(), alone+dependOn(t, second, a))
				if how == "import" {
					r.c.must("state", "rm", b)
					r.c.must("import", b, r.id)
				}
				args := []string{"plan", "-destroy", "-target=" + b, "-out=x.tfplan"}
				if how == "earlier-refresh" {
					r.c.must("apply", "-refresh-only", "-auto-approve")
					args = append(args, "-refresh=false")
				}
				mustSay(t, "the plan", flatText(r.c.must(args...)), sharedGoesWarning, r.id, r.uid,
					"Take the address that this plan destroys out of the state, and then out of the configuration: terraform state rm '<address>'")
				r.requireKept()

				r.c.must("state", "rm", b)
				writeFile(t, r.mainFile(), alone)
				if out := r.c.must("plan"); strings.Contains(out, "two addresses") || strings.Contains(out, twoRowsTitle) {
					t.Errorf("the plan after the advice still warns:\n%s", out)
				}
				r.requireBoundUID(a, r.uid)
				if out := r.c.must("destroy", "-auto-approve"); strings.Contains(flatText(out), sharedGoesWarning) {
					t.Errorf("the destroy of the only address still warns:\n%s", out)
				}
				r.requireDeletes(1)
			})
		}
	}
}

var firstDependency = regexp.MustCompile(`(?m)^(\s*depends_on\s*= \[)`)

// dependOn makes the resource in block wait for address too.
func dependOn(t *testing.T, block, address string) string {
	t.Helper()
	if firstDependency.MatchString(block) {
		return firstDependency.ReplaceAllString(block, "${1}"+address+", ")
	}
	head, rest, found := strings.Cut(block, "{\n")
	if !found {
		t.Fatalf("no resource in:\n%s", block)
	}
	return head + "{\n  depends_on = [" + address + "]\n\n" + rest
}

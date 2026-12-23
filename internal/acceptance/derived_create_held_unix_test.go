//go:build unix

package acceptance

import (
	"fmt"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func heldNetwork(name, alias, token, extra string) string {
	if alias != "" {
		extra = "  provider = " + provider.ProviderTypeName + "." + alias + "\n" + extra
	}
	return formatHCL(fmt.Sprintf("resource %q %q {\n  create_token = %q\n%s%s}\n", networkType, name, token, extra, generatedNetworkFabric))
}

func writeAliased(c *cliRun, bodies ...string) {
	aliases := fmt.Sprintf("provider %[1]q {}\nprovider %[1]q {\n  alias = \"b\"\n}\n", provider.ProviderTypeName)
	c.write(formatHCL(aliases + strings.Join(bodies, "")))
}

// An earlier apply holds the network at address a. A second address that
// reuses its token derives the same ID, so it must not adopt that network. A
// saved plan warns. The single provider can also refuse it.
func TestAccGeneratedCreate_RefusesATokenHeldAtAnotherAddress(t *testing.T) {
	fakeOnly(t, "it reuses a token held in state against the fake")
	t.Parallel()
	for _, tc := range []struct{ name, alias, extra string }{
		{name: "same-provider"},
		{name: "alias", alias: "b"},
		{name: "alias-after-the-read", alias: "b", extra: "  depends_on = [" + networkType + ".a]\n"},
	} {
		for _, saved := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/saved-plan=%t", tc.name, saved), func(t *testing.T) {
				t.Parallel()
				c := newCLIRun(t)
				token := fmt.Sprintf("acc-held-%s-%t", tc.name, saved)
				first := heldNetwork("a", "", token, "")
				writeAliased(c, first)
				c.destroyOnCleanup()
				c.must("apply", "-auto-approve")

				writeAliased(c, first, heldNetwork("b", tc.alias, token, tc.extra))
				args := []string{"apply", "-auto-approve", "-no-color"}
				if saved {
					args = []string{"plan", "-out=held.tfplan", "-no-color"}
				}
				out, code := c.runCode(args...)
				refused := code == 1 && (strings.Contains(out, "Duplicate create token") || strings.Contains(out, "already held in state"))
				warned := saved && code == 0 && strings.Contains(out, "Warning: The create token is already used by an object in state")
				if !refused && !warned {
					t.Errorf("reusing a held token exited %d without a refusal or a saved plan's warning:\n%s", code, out)
				}
				if tc.alias != "" && !saved {
					c.must("destroy", "-auto-approve")
					return
				}
				if list := strings.Fields(c.must("state", "list")); len(list) != 1 {
					t.Errorf("state holds %v, want one address for the one network", list)
				}
				writeAliased(c, first)
				c.must("plan", "-detailed-exitcode")
			})
		}
	}
}

// Changes that keep one address for each object go through.
func TestAccGeneratedCreate_AliasesAllowMovesReplacementsAndOtherProjects(t *testing.T) {
	fakeOnly(t, "it moves and replaces networks against the fake")
	t.Parallel()
	const cbd = "  lifecycle {\n    create_before_destroy = true\n  }\n"
	moved := fmt.Sprintf("moved {\n  from = %[1]s.a\n  to   = %[1]s.b\n}\n", networkType)
	for _, tc := range []struct {
		name          string
		before, after []string
		args          []string
		want          int
	}{
		{name: "moved", want: 1,
			before: []string{heldNetwork("a", "", "acc-allow-moved", "")},
			after:  []string{heldNetwork("b", "b", "acc-allow-moved", ""), moved}},
		{name: "replaced", want: 2, args: []string{"-replace=" + networkType + ".a"},
			before: []string{heldNetwork("a", "", "acc-allow-replaced-1", cbd), heldNetwork("other", "b", "acc-allow-other", "")},
			after:  []string{heldNetwork("a", "", "acc-allow-replaced-2", cbd), heldNetwork("other", "b", "acc-allow-other", "")}},
		{name: "project", want: 2,
			before: []string{heldNetwork("a", "", "acc-allow-project", "")},
			after:  []string{heldNetwork("a", "", "acc-allow-project", ""), heldNetwork("b", "b", "acc-allow-project", "  project = \"example\"\n")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			writeAliased(c, tc.before...)
			c.destroyOnCleanup()
			c.must("apply", "-auto-approve")
			writeAliased(c, tc.after...)
			c.must(append([]string{"apply", "-auto-approve"}, tc.args...)...)
			if list := strings.Fields(c.must("state", "list")); len(list) != tc.want {
				t.Errorf("state holds %v, want %d addresses", list, tc.want)
			}
			c.must("plan", "-detailed-exitcode")
		})
	}
}

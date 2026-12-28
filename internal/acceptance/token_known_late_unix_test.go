//go:build unix

package acceptance

import (
	"fmt"
	"strings"
	"testing"
)

// The token comes from a resource of the same apply, so the plan can't tell
// whether it's a new one.
func TestAccCreateToken_KnownOnlyAtApply(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it edits clusters the test made")
	for _, tc := range []struct{ name, display, token string }{
		{"another token and a name", "after", laterToken},
		{"another token", "before", laterToken},
		{"the same token and a name", "after", earlierToken},
		{"the same token", "before", earlierToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "late-known-" + strings.ReplaceAll(tc.name, " ", "-")
			path := clusterAPIPath(name)
			c := newCLIRun(t)
			c.write(retagged(earlierToken).config(name))
			c.must("apply", "-auto-approve")
			uid := fakeUID(t, path)
			after := retagged(tc.token)
			after.display = tc.display
			config := strings.Replace(after.config(name), fmt.Sprintf("%q", tc.token), "terraform_data.token.output", 1) +
				fmt.Sprintf("\nresource \"terraform_data\" \"token\" {\n  input = %q\n}\n", tc.token)
			c.write(formatted(config))
			c.step("apply", 0, "create token tag may be written", "apply", "-auto-approve")
			if got := fakeTags(t, path)[createTokenKey]; got != tc.token {
				t.Errorf("the cluster holds token %q, want %q", got, tc.token)
			}
			if got := decodeFakeRow(t, path)["displayName"]; got != tc.display || fakeUID(t, path) != uid {
				t.Errorf("the cluster is named %v, want %s", got, tc.display)
			}
			c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
			c.step("destroy", 0, "", "destroy", "-auto-approve")
		})
	}
}

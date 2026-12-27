//go:build unix

package acceptance

import (
	"strings"
	"testing"
)

// A killed token write and lost private data leave only the row's UID to prove
// the cluster. The apply that recovers it records that UID in private data.
func TestAccCreateToken_RecoveryRecordsTheUID(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds an answer and edits state")
	adopt := func(config string) string {
		return formatted(strings.Replace(config, "  node_pool", "  adopt_only = true\n  on_create_timeout = \"keep\"\n  node_pool", 1))
	}
	for _, how := range []string{"apply", "apply -refresh=false", "another token first", "adopt"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			name := dashed("records-uid", how)
			uid := ""
			c := killedAtToken(t, name, retagged(laterToken))
			uid = fakeUID(t, clusterAPIPath(name))
			dropPrivateData(t, c)
			args := []string{"apply", "-auto-approve"}
			switch how {
			case "apply -refresh=false":
				args = append(args, "-refresh=false")
			case "another token first":
				c.write(retagged("a-third-token").config(name))
				c.step("another token", 0, tokenRewritten, args...)
				requireToken(t, name, "a-third-token")
				if got := c.heldUID(clusterType + ".test"); got != uid {
					t.Errorf("after another token private data holds uid %q, want %q", got, uid)
				}
				c.write(retagged(laterToken).config(name))
			case "adopt":
				c.write(adopt(retagged(laterToken).config(name)))
			}
			c.step("the recovery", 0, "", args...)
			if got := c.heldUID(clusterType + ".test"); got != uid {
				t.Errorf("private data holds uid %q, want %q", got, uid)
			}
			c.finishes(name, uid)
		})
	}
}

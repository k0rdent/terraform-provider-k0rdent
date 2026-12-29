package provider

import (
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

// TestKeepAdviceForAFailedObject checks that recovery advice accounts for
// automatic replacement after a confirmed create failure. Running `terraform
// untaint` alone won't prevent it.
func TestKeepAdviceForAFailedObject(t *testing.T) {
	t.Parallel()
	const keep = "set `on_failed = \"keep\"` before you untaint it"
	for _, tc := range []struct{ kind, state, want, not string }{
		{nameCluster, failedState, keep, "also after an untaint"},
		{instanceGroupKind, failedState, "replaces it also after an untaint", "on_failed"},
		{nameCluster, creatingState, "terraform untaint", "on_failed"},
		{instanceGroupKind, creatingState, "terraform untaint", "also after an untaint"},
	} {
		for _, keeps := range []bool{false, true} {
			e := existing{kind: tc.kind, id: "x", state: tc.state, keeps: keeps, resourceName: "k0rdent_x"}
			var diags diag.Diagnostics
			e.warnReplacing(&diags)
			for from, text := range map[string]string{"replacementAdvice": e.replacementAdvice(), "warnReplacing": diagText(diags)} {
				if want := strings.TrimPrefix(tc.want, "terraform "); !strings.Contains(text, want) || strings.Contains(text, tc.not) {
					t.Errorf("%s of a %s %s, keep %t: want %q and not %q:\n%s", from, tc.state, tc.kind, keeps, want, tc.not, text)
				}
			}
		}
	}
}

package provider

import (
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestInstanceGroupReplacementWithoutCreateProof(t *testing.T) {
	fake := startLifecycleFake(t)
	for _, origin := range []string{"admitted-reply-dropped", "created-outside-this-run"} {
		t.Run(origin, func(t *testing.T) {
			c := replaceGroup(t, fake, origin)
			prior, private := c.null, []byte(nil)
			if origin == "admitted-reply-dropped" {
				prior, private = c.interruptCreate(t)
			} else {
				c.observe(t)
			}
			live, err := c.sender.inspect(t.Context())
			if err != nil || live.UID == "" || live.UID == c.old.UID {
				t.Fatalf("replacement UID %q, old UID %q, read error %v", live.UID, c.old.UID, err)
			}

			run := lifecycleGroupRun(t, fake.URL, c.id, fake, 2, 0)
			result := run.apply(t.Context(), prior, run.plan(prior, private))
			text := protoDiagText(result.diags)
			if !result.state.IsNull() || len(diagnosticErrors(result.diags)) != 1 ||
				!strings.Contains(text, "Nothing shows that this configuration created instance group") ||
				!strings.Contains(text, adoptLine(live.UID)) {
				t.Fatalf("retry did not keep the group unclaimed and name its UID: %s", text)
			}
			after, err := c.sender.inspect(t.Context())
			if err != nil || after.UID != live.UID {
				t.Fatalf("retry changed the group from %q to %q, read error %v", live.UID, after.UID, err)
			}
			t.Logf("A new runner with no prior row saw a group at the configured ID and refused to claim UID %s.", live.UID)
			if origin == "admitted-reply-dropped" {
				run.config = withValues(t, run.config, map[string]tftypes.Value{"adopt_uid": str(live.UID)})
				adopted := run.apply(t.Context(), prior, run.plan(prior, private))
				if errors := diagnosticErrors(adopted.diags); len(errors) != 0 {
					t.Fatalf("adopt with the confirmed UID: %v", errors)
				}
				checkResumedReplacement(t, adopted, c.sender, live.UID)
			}
		})
	}
}

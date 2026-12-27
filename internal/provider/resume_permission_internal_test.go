package provider

import (
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestResumeSelfLinkWithUnknownPermission(t *testing.T) {
	for _, kind := range []string{"file store", "network", "instance group"} {
		t.Run(kind, func(t *testing.T) {
			platform, run := resumableRunWithTimeouts(t, kind, nil)
			serveResumeLink(platform, kind, "stable")
			first := interruptedCreate(run, platform)
			if !r3Marker(t, first.private) {
				t.Fatal("expected an interrupted create")
			}
			prior, private := run.read(first.state, first.private)
			old := stringFromState(t, prior, nameSelfLink)
			if old == nil || *old == "" {
				t.Fatal("missing link after refresh")
			}
			original := run.config
			run.config = withValues(t, original, map[string]tftypes.Value{
				allowReplaceAttribute: tftypes.NewValue(tftypes.Bool, tftypes.UnknownValue),
			})
			plan := run.plan(prior, private)
			if len(plan.replace) != 0 || recoveryValue(t, plan.state, allowReplaceAttribute).IsKnown() {
				t.Fatal("expected unresolved permission without a replacement")
			}
			checkPlannedSelfLink(t, kind, "stable", old, plan.state)

			// An unresolved edit can still change the link.
			permission := run.config
			run.config = withValues(t, permission, map[string]tftypes.Value{"description": tftypes.NewValue(tftypes.String, tftypes.UnknownValue)})
			edit := run.plan(prior, private)
			checkPlannedSelfLink(t, kind, "mixed", old, edit.state)

			run.config = withValues(t, permission, map[string]tftypes.Value{"id": str("different-name")})
			_, errs := run.tryPlan(prior, private)
			if !strings.Contains(strings.Join(errs, " "), "Changing `id` would replace") {
				t.Fatalf("expected a replacement refusal, got %v", errs)
			}
		})
	}
}

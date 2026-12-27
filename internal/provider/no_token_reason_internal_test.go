package provider

import (
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// The configuration has an `id` and no `create_token`, and the object exists.
// The plan says why nothing shows that it's this configuration's. Only a kind
// without tags may say that a token couldn't be on the object.
func TestAPlanWithoutATokenGivesTheRightReason(t *testing.T) {
	t.Parallel()
	const unset, untagged = "this configuration sets no `create_token`", "no tags to carry a create token"
	for kind, says := range map[string]string{
		ownership.Network: unset, ownership.SecurityGroup: unset, ownership.Subnet: unset,
		ownership.FileStore: untagged, ownership.Project: untagged, ownership.InstanceGroup: untagged,
		// These two have a text of their own.
		ownership.Cluster: "it carries no create token from this provider", ownership.VPCPeering: "already has peering",
	} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			w := start(t, kind, ownership.NoRow, ownership.Ready, ownership.NoProof)
			w.p.forget()
			done := w.apply()
			text := strings.Join(done.planWarns, "\n")
			containsAll(t, "the plan", text, w.at, says)
			if w.cell.Kind.Tagged && strings.Contains(text, untagged) {
				t.Errorf("the plan says that a kind with tags has none:\n%s", text)
			}
			if got := w.sent(); got != "" || len(done.applyErrs) == 0 {
				t.Errorf("the apply sent %q and failed with %q, want a refusal that sends nothing", got, done.applyErrs)
			}
		})
	}
}

package provider

import (
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// An object with another create token than the configured one is refused, also
// with `adopt_uid`. The message asks for the token and gives no way around it.
// Without `create_token`, `adopt_uid` is a proof and takes the object over.
func TestAnObjectWithAnotherTokenIsTakenOverOnlyWithoutTheConfiguredOne(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{ownership.Cluster, ownership.Network, ownership.Subnet, ownership.SecurityGroup} {
		for _, proof := range []ownership.Proof{ownership.OtherToken, ownership.UIDOtherToken, ownership.DerivedOtherToken} {
			if kind == ownership.Cluster && proof == ownership.DerivedOtherToken {
				continue // A cluster always has an `id` of its own.
			}
			t.Run(kind+"/"+string(proof), func(t *testing.T) {
				t.Parallel()
				w := start(t, kind, ownership.NoRow, ownership.Ready, proof)
				uid := w.liveUID()
				done := w.apply()
				if len(done.applyErrs) == 0 || done.row != nil || w.sent() != "" {
					t.Fatalf("want a refusal without a row or a write, got %+v and %q", done, w.sent())
				}
				said := strings.Join(done.applyErrs, "\n")
				containsAll(t, "the refusal", said, "Set `create_token` back", "manages it")
				if strings.Contains(said, adoptLine(uid)) {
					t.Errorf("the refusal says how to get around the token:\n%s", said)
				}
				w.set(map[string]any{createTokenAttribute: nil, "id": w.at, adoptUIDAttribute: uid})
				w.applies()
				w.keeps(uid)
				w.settled()
			})
		}
	}
}

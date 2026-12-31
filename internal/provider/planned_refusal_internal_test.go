package provider

import (
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// A lower ceiling only warns at plan, so that `terraform destroy` can plan. The
// update refuses it. An adopt-only plan sends nothing, so it has nothing to refuse.
func TestLowerStorageCeilingIsRefusedByTheUpdate(t *testing.T) {
	t.Parallel()
	const ref = replacementCatalog + "cpu-general"
	for _, adopt := range []bool{false, true} {
		f := newReferenceReplacement(t, ownership.Cluster, ref)
		settings := map[string]any{"storage_ceiling_gib": 100}
		raise := f.run(t, ownership.Cluster, settings)
		core := ownershipCore{t: t, start: func() *protocolRun { return raise }, between: raise.configure}
		raised := core.apply(t.Context(), f.prior)
		if raised.failed() || raised.row == nil {
			t.Fatalf("raise: plan errors %q, apply errors %q", raised.planErrs, raised.applyErrs)
		}

		settings = map[string]any{"storage_ceiling_gib": 50, nameDisplayName: "renamed", adoptOnlyAttribute: adopt}
		lower := f.run(t, ownership.Cluster, settings)
		core = ownershipCore{t: t, start: func() *protocolRun { return lower }, between: lower.configure}
		done := core.apply(t.Context(), raised.row)
		if len(done.planErrs) != 0 {
			t.Errorf("adopt_only = %t: the plan fails with %q", adopt, done.planErrs)
		}
		const refused = "The storage ceiling can't be lowered"
		warned := strings.Contains(strings.Join(done.planWarns, "\n"), refused)
		failed := strings.Contains(strings.Join(done.applyErrs, "\n"), refused)
		if warned == adopt || failed == adopt {
			t.Errorf("adopt_only = %t: warned %t, refused %t. Plan warnings %q, apply errors %q", adopt, warned, failed, done.planWarns, done.applyErrs)
		}
	}
}

//go:build unix

package acceptance

import (
	"fmt"
	"testing"
)

func TestAccExplicitToken_KeepsTheAdoptedObjectAcrossApplies(t *testing.T) {
	fakeOnly(t, "it checks that deposed cleanup leaves an adopted object with an explicit ID")
	t.Parallel()
	for _, tc := range generatedCreateCases() {
		if tc.resource == fileStoreType || tc.resource == projectType {
			continue // Only an ID that comes from the token proves these.
		}
		for _, mode := range []string{"apply", "saved-plan"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				id := "acc-explicit-receipt-" + tc.name + "-" + mode
				explicit := tc
				explicit.fields += fmt.Sprintf("  id = %q\n", id)
				checkSplitDeposed(t, explicit, mode, id)
			})
		}
	}
}

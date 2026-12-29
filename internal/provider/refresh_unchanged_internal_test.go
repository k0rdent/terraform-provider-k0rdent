package provider

import (
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// TestARefreshThatLearnsNothingKeepsTheRow checks that a refresh with no new
// information preserves the row and its private data. A change to private data
// alone can make `terraform plan -refresh-only -detailed-exitcode` return 2
// without showing what changed.
func TestARefreshThatLearnsNothingKeepsTheRow(t *testing.T) {
	t.Parallel()
	for _, kind := range ownership.Kinds() {
		proof := ownership.NoProof
		if kind.Tagged {
			proof = ownership.TokenProof // Without one, the platform's tags differ from the row's.
		}
		for name, make := range map[string]func(t *testing.T) *ownedWorld{
			"created": func(t *testing.T) *ownedWorld {
				t.Helper()
				return start(t, kind.Name, ownership.ReadyRow, ownership.Ready, proof)
			},
			"taken over": func(t *testing.T) *ownedWorld {
				t.Helper()
				found := ownership.UIDProof
				if !kind.Creates {
					found = ownership.NoProof
				}
				w := start(t, kind.Name, ownership.NoRow, ownership.Ready, found)
				w.applies()
				return w
			},
			"resumed": func(t *testing.T) *ownedWorld {
				t.Helper()
				w := start(t, kind.Name, ownership.UnfinishedRow, ownership.Ready, proof)
				w.applies()
				return w
			},
		} {
			if name == "resumed" && kind.Name == ownership.Project {
				continue // Its create answers with a finished object.
			}
			t.Run(kind.Name+"/"+name, func(t *testing.T) {
				t.Parallel()
				w := make(t)
				done := w.core().refreshOnly(w.row)
				if len(done.planErrs) != 0 || done.row == nil {
					t.Fatalf("the refresh ended with errors %q and the row %v", done.planErrs, done.row)
				}
				if !done.row.value.Equal(w.row.value) {
					diffs, err := w.row.value.Diff(done.row.value)
					t.Errorf("the refresh changed %v (%v)", diffs, err)
				}
				if string(done.row.private) != string(w.row.private) {
					t.Errorf("the refresh changed the private data from %s to %s", w.row.private, done.row.private)
				}
			})
		}
	}
}

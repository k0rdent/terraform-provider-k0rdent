package provider

import (
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestOwnershipFileStoreFailedChangeRepairsInPlace(t *testing.T) {
	for _, row := range []ownership.Row{ownership.ReadyRow, ownership.NoRow} {
		t.Run(string(row), func(t *testing.T) {
			w := start(t, ownership.FileStore, row, ownership.Ready, ownership.UIDProof)
			w.failFileStoreExpansion("expansion-fails-once")
			w.set(map[string]any{nameCapacityGiB: failedExpansionCapacity})
			w.p.forget()
			w.cell.Live = ownership.FailedLater

			got := w.observe()
			want, _ := w.cell.End()
			if miss := w.differs(got, want); miss != "" {
				t.Errorf("%s: %s, plan=%q apply=%q", w.cell.Name(), miss, got.planned, got.applied)
			}
		})
	}
}

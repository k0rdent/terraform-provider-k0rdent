package ownership

import (
	"slices"
	"testing"
)

func TestFileStoreWithFailedChangeCanEnterTheTable(t *testing.T) {
	kinds := Kinds()
	kind := kinds[slices.IndexFunc(kinds, named(FileStore))]
	for _, row := range []Row{NoRow, ReadyRow, UnfinishedRow, TaintedRow} {
		cell := Cell{Kind: kind, Row: row, Live: FailedLater, Proof: UIDProof, Command: Apply}
		if why := cell.Impossible(); why != "" {
			t.Errorf("%s was excluded: %s", cell.Name(), why)
		}
	}
	unknown := Cell{Kind: kind, Row: NoRow, Live: FailedUnknown, Proof: UIDProof, Command: Apply}
	if unknown.Impossible() == "" {
		t.Errorf("%s was included despite the store state distinguishing the failures", unknown.Name())
	}
}

package ownership

import (
	"slices"
	"testing"
)

// TestEveryEntryOfTheTableIsUsed checks that every ending applies to a possible
// cell and every reason for excluding a cell occurs in the table.
// TestOwnershipTable in internal/provider runs the possible cells.
func TestEveryEntryOfTheTableIsUsed(t *testing.T) {
	t.Parallel()
	possible, ends, reasons := 0, map[int]int{}, map[string]int{}
	for _, cell := range Cells() {
		if why := cell.Impossible(); why != "" {
			reasons[why]++
			continue
		}
		possible++
		ends[cell.ending()]++
	}
	for i, e := range endings {
		if ends[i] == 0 {
			t.Errorf("no cell ends as ending %d says: %+v", i, e)
		}
	}
	for _, i := range impossibles {
		if reasons[i.why] == 0 {
			t.Errorf("no cell is impossible because %s", i.why)
		}
	}
	if possible == 0 {
		t.Error("the table has no possible cell")
	}
}

// Every value of every dimension is in a cell that runs, and so is each rule.
func TestEveryValueOfTheTableRuns(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	rules := map[int]bool{}
	for _, cell := range Cells() {
		if cell.Impossible() != "" {
			continue
		}
		for _, value := range []string{cell.Kind.Name, string(cell.Row), string(cell.Live), string(cell.Proof), string(cell.Command)} {
			seen[value] = true
		}
		_, rule := cell.End()
		rules[rule] = true
	}
	var all []string
	for _, k := range Kinds() {
		all = append(all, k.Name)
	}
	all = append(all, texts(Rows())...)
	all = append(all, texts(Lives())...)
	all = append(all, texts(Proofs())...)
	all = append(all, texts(Commands())...)
	for _, value := range all {
		if !seen[value] {
			t.Errorf("no cell runs with %q", value)
		}
	}
	for rule := nameRule; rule <= planRule; rule++ {
		if !rules[rule] {
			t.Errorf("rule %d decides no cell", rule)
		}
	}
}

func texts[T ~string](values []T) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		out = append(out, string(v))
	}
	return out
}

// TestNoCellWritesToAnObjectWithoutProof checks that a resource that creates
// objects leaves an unrecognized object untouched when ownership can't be
// proved. A webhook has no name to share, so its create makes another one beside
// it, and may send nothing else.
func TestNoCellWritesToAnObjectWithoutProof(t *testing.T) {
	t.Parallel()
	unproven := []Proof{
		OtherToken, LostToken, DerivedOtherToken, DerivedLostToken, NoProof, UIDOtherToken, OtherUID, OwnedByPlatform, UIDOwnedByPlatform,
	}
	for _, cell := range Cells() {
		strange := cell.Live == Another || cell.Row == NoRow && slices.Contains(slices.Concat(failures, []Live{Creating, Ready}), cell.Live)
		if cell.Impossible() != "" || !strange || !slices.Contains(unproven, cell.Proof) || !cell.Kind.Creates {
			continue
		}
		end, _ := cell.End()
		if cell.Kind.Name == Webhook && cell.Proof == NoProof && end.Sent == creates && end.Object == New {
			continue
		}
		if end.Sent != "" || end.Object != Untouched {
			t.Errorf("%s sends %q and leaves the object %q", cell.Name(), end.Sent, end.Object)
		}
	}
}

// TestOnlyAProvenFailedCreateIsReplaced checks that a plain apply replaces an
// untainted failed object only if creation is known to have failed. Apply
// mustn't report success if it leaves the failed object untouched without
// sending a request.
func TestOnlyAProvenFailedCreateIsReplaced(t *testing.T) {
	t.Parallel()
	for _, cell := range Cells() {
		if cell.Impossible() != "" || !slices.Contains(failures, cell.Live) || cell.Command != Apply {
			continue
		}
		end, _ := cell.End()
		if end.Object == New && cell.Row != TaintedRow && !slices.Contains(failedCreates, cell.Live) {
			t.Errorf("%s replaces an object that may have been ready", cell.Name())
		}
		if end.Exit == Succeeds && end.Object == Untouched && end.Sent == "" {
			t.Errorf("%s succeeds over a failed object", cell.Name())
		}
	}
}

package main

import (
	"strings"
	"testing"
	"testing/fstest"
)

func TestRatchetReportsGrowthWithoutRaise(t *testing.T) {
	t.Parallel()
	before := sizeSnapshot{actual: sizes{100, 100, 100}, recorded: sizes{100, 100, 100}}
	after := before
	after.actual[weightedCRUD] = 101
	requireSizeFinding(t, sizeFindings(after, nil, false), "R1")

	// Updating the checked-in row cannot approve its own increase.
	after.recorded = after.actual
	requireSizeFinding(t, sizeFindings(after, &before, false), "R1")
}

func TestGrowthBelowStaleCeilingStillWarns(t *testing.T) {
	t.Parallel()
	base := sizeSnapshot{actual: sizes{90, 100, 100}, recorded: sizes{100, 100, 100}}
	head := base
	head.actual[weightedCRUD]++
	requireSizeFinding(t, sizeFindings(head, &base, false), "warning: R1: Weighted CRUD lines grew from 90.00 to 91.00")
}

func TestRatchetAcceptsReviewedRaise(t *testing.T) {
	t.Parallel()
	before := sizeSnapshot{actual: sizes{100, 100, 100}, recorded: sizes{100, 100, 100}}
	after := before
	after.actual[weightedCRUD], after.recorded[weightedCRUD] = 101, 101
	after.raises = []sizeReason{{weightedCRUD, 100, 101, "12", "new lifecycle"}}
	if err := sizeFindings(after, &before, false); err != nil {
		t.Fatal(err)
	}
	// An identically named historical approval cannot approve new growth.
	before.raises = after.raises
	requireSizeFinding(t, sizeFindings(after, &before, false), "R1")
}

func TestRatchetReportsStaleBaselineAfterDrop(t *testing.T) {
	t.Parallel()
	after := sizeSnapshot{actual: sizes{99.49, 100, 100}, recorded: sizes{100, 100, 100}}
	requireSizeFinding(t, sizeFindings(after, nil, false), "R2", "lower the row to 99.49")
	after.actual[weightedCRUD] = 99.50
	if err := sizeFindings(after, nil, false); err != nil {
		t.Fatalf("drop of exactly half a line: %v", err)
	}
}

func TestRatchetLabelsExistingLedgerGaps(t *testing.T) {
	t.Parallel()
	recorded := sizes{100, 100, 100}
	base := sizeSnapshot{actual: sizes{101, 100, 99}, recorded: recorded}
	for _, tc := range []struct {
		name   string
		actual sizes
		want   []string
	}{
		{name: "unchanged", actual: sizes{101, 100, 99},
			want: []string{"existing on base: R1: Weighted CRUD lines", "existing on base: R2: SDK fake lines"}},
		{name: "smaller", actual: sizes{100.99, 100, 99.01},
			want: []string{"existing on base: R1: Weighted CRUD lines", "existing on base: R2: SDK fake lines", "warning: R1: SDK fake lines grew"}},
		{name: "larger", actual: sizes{101.01, 100, 98.99},
			want: []string{"warning: R1: Weighted CRUD lines", "warning: R2: SDK fake lines"}},
		{name: "fixed", actual: sizes{100, 100, 99.50},
			want: []string{"warning: R1: SDK fake lines grew"}},
		{name: "new metric and reversed rules", actual: sizes{99, 98, 101},
			want: []string{"warning: R2: Weighted CRUD lines", "warning: R2: SDK client lines", "warning: R1: SDK fake lines"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			head := sizeSnapshot{actual: tc.actual, recorded: recorded}
			output := sizeWarnings(t, sizeFindings(head, &base, false))
			lines := strings.Split(strings.TrimSpace(output), "\n\n")
			if len(lines) != len(tc.want) {
				t.Fatalf("findings = %q, want %v", output, tc.want)
			}
			for i, prefix := range tc.want {
				if !strings.HasPrefix(lines[i], prefix) {
					t.Errorf("finding = %q, want prefix %q", lines[i], prefix)
				}
			}
		})
	}

	head := base
	head.actual[weightedCRUD], head.recorded[weightedCRUD] = 102, 101
	requireSizeFinding(t, sizeFindings(head, &base, false),
		"existing on base: R1: Weighted CRUD lines measured 102.00, above the recorded ceiling of 101.00",
		"warning: R1: raising Weighted CRUD lines from 100.00 to 101.00")
}

func TestRatchetReportsProviderToSDKMove(t *testing.T) {
	t.Parallel()
	// Independent of R1 and R2, test the actual deltas from the edited
	// project Create move. Keep the recorded SDK row equal across snapshots.
	before := sizeSnapshot{actual: sizes{3160.75, 8570, 8039}, recorded: sizes{3160.75, 8578, 8039}}
	after := sizeSnapshot{actual: sizes{3156.24, 8578, 8039}, recorded: sizes{3156.24, 8578, 8039}}
	requireSizeFinding(t, sizeFindings(after, &before, false), "R3")

	after.raises = []sizeReason{{clientLines, 8570, 8578, "12", "reviewed SDK growth"}}
	if err := sizeFindings(after, &before, false); err != nil {
		t.Fatal(err)
	}
}

func TestRatchetReportsDropWithGoldenChange(t *testing.T) {
	t.Parallel()
	before := sizeSnapshot{actual: sizes{100, 100, 100}, recorded: sizes{100, 100, 100}}
	after := sizeSnapshot{actual: sizes{98, 100, 100}, recorded: sizes{98, 100, 100}}
	requireSizeFinding(t, sizeFindings(after, &before, true), "R4")
	if err := sizeFindings(after, &before, false); err != nil {
		t.Fatal(err)
	}
	after.raises = []sizeReason{{weightedCRUD, 100, 98, "12", "the new golden preserves the same refusal"}}
	if err := sizeFindings(after, &before, true); err != nil {
		t.Fatal(err)
	}
}

func TestRemovedTestNeedsLedgerRow(t *testing.T) {
	t.Parallel()
	test := testName{"TestRefusesOversize", "internal/k0rdent/sdk"}
	tree := fstest.MapFS{
		"internal/provider/provider_test.go":  {Data: []byte("package provider\nfunc TestKeepProvider(t *testing.T) {}\n")},
		"internal/k0rdent/sdk/client_test.go": {Data: []byte("package sdk\nfunc TestRefusesOversize(t *testing.T) {}\n")},
	}
	before := sizeSnapshot{actual: sizes{100, 100, 100}, recorded: sizes{100, 100, 100}, tests: fixtureTestInventory(t, tree)}
	tree["internal/k0rdent/sdk/client_test.go"] = &fstest.MapFile{Data: []byte("package sdk\n")}
	after := sizeSnapshot{actual: before.actual, recorded: before.recorded, tests: fixtureTestInventory(t, tree)}
	requireSizeFinding(t, sizeFindings(after, &before, false), "R5", test.name)

	after.removals = []removedTest{{test, "TestReadCapsSize", "12"}}
	if err := sizeFindings(after, &before, false); err != nil {
		t.Fatal(err)
	}
	before.removals = after.removals
	requireSizeFinding(t, sizeFindings(after, &before, false), "R5")
}

func fixtureTestInventory(t *testing.T, tree fstest.MapFS) map[testName]bool {
	t.Helper()
	names, err := testInventory(tree)
	if err != nil {
		t.Fatal(err)
	}
	return names
}

func sizeWarnings(t *testing.T, findings []error) string {
	t.Helper()
	var out strings.Builder
	if err := printSizeFindings(&out, findings); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func requireSizeFinding(t *testing.T, findings []error, messages ...string) {
	t.Helper()
	output := sizeWarnings(t, findings)
	if !strings.Contains(output, "warning: ") {
		t.Fatalf("expected a warning, got %q", output)
	}
	for _, message := range messages {
		if !strings.Contains(output, message) {
			t.Fatalf("got %q, want a finding containing %q", output, message)
		}
	}
}

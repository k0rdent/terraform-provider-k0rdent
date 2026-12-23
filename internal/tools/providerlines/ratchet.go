package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

const (
	weightedCRUD = iota
	clientLines
	fakeLines
	measureCount
)

const (
	sizeBaseline = "ci/code-size.tsv"
	sizeReasons  = "ci/code-size-raises.tsv"
	removedTests = "ci/tests-removed.tsv"
	goldenDir    = "internal/acceptance/testdata/lifecycle/"
)

type sizeMetric struct {
	product string
	name    string
	label   string
}

var sizeMetrics = [measureCount]sizeMetric{
	{"provider", "weighted-crud", "Weighted CRUD lines"},
	{"sdk", "client-lines", "SDK client lines"},
	{"sdk", "fake-lines", "SDK fake lines"},
}

type sizes [measureCount]float64

func productSizes(r report) sizes {
	return sizes{r.lineEquivalent(r.WeightedCRUD), r.lineEquivalent(float64(r.SDKClientLines)), r.lineEquivalent(float64(r.SDKFakeLines))}
}

func (r report) lineEquivalent(units float64) float64 {
	if r.UnitsPerLine > 0 {
		units /= r.UnitsPerLine
	}
	return math.Round(units*100) / 100
}

func formatSize(metric int, lines float64) string {
	if metric == weightedCRUD || math.Trunc(lines) != lines {
		return fmt.Sprintf("%.2f", lines)
	}
	return fmt.Sprintf("%.0f", lines)
}

type sizeReason struct {
	metric   int
	from, to float64
	pr       string
	reason   string
}

type testName struct {
	name string
	pkg  string
}

type removedTest struct {
	testName
	caughtBy string
	pr       string
}

type sizeSnapshot struct {
	actual, recorded sizes
	raises           []sizeReason
	removals         []removedTest
	tests            map[testName]bool
	files            []sourceFile
	graph            graphCensus
	uncoveredImports []string
}

func loadSizeSnapshot(tree fs.FS, baseline string, result report, base bool) (sizeSnapshot, error) {
	s := sizeSnapshot{actual: productSizes(result), files: result.legacyFiles, uncoveredImports: result.uncoveredImports}
	var err error
	s.recorded, err = readSizes(tree, baseline)
	if base && errors.Is(err, fs.ErrNotExist) {
		// A branch installing the ratchet has no previous ledger.
		s.recorded, err = s.actual, nil
	}
	if err != nil {
		return s, err
	}
	s.raises, err = readSizeReasons(tree, base)
	if err != nil {
		return s, err
	}
	s.removals, err = readRemovedTests(tree, base)
	return s, err
}

func printCodeSize(out io.Writer, result report, recorded sizes) error {
	w := cliout.New(out)
	w.Println("## Code size (information only)")
	w.Println()
	raw := result.lineEquivalent(float64(result.RawCRUD))
	w.Printf("Measured %d managed resources and %s raw CRUD lines.\n\n", result.Managed, formatSize(clientLines, raw))
	w.Println("| Measure | Current | Baseline |")
	w.Println("| --- | ---: | ---: |")
	actual := productSizes(result)
	for i, metric := range sizeMetrics {
		w.Printf("| %s | %s | %s |\n", metric.label, formatSize(i, actual[i]), formatSize(i, recorded[i]))
	}
	w.Printf("\nInformational: %s handwritten provider code lines and %s handwritten SDK code lines.\n",
		formatSize(clientLines, result.lineEquivalent(float64(result.ProviderLines))),
		formatSize(clientLines, result.lineEquivalent(float64(result.SDKClientLines+result.SDKFakeLines))))
	if result.TestedAttributes > 0 {
		w.Printf("\nInformational: %.2f weighted CRUD lines and %.2f raw CRUD lines per tested attribute (%d tested attributes).\n",
			actual[weightedCRUD]/float64(result.TestedAttributes), raw/float64(result.TestedAttributes),
			result.TestedAttributes)
	}
	return w.Err()
}

type existingSizeFinding struct{ error }

func printSizeFindings(out io.Writer, findings []error) error {
	w := cliout.New(out)
	if len(findings) == 0 {
		w.Println("\nNo code-size findings.")
	}
	for _, finding := range findings {
		label := "warning"
		if _, existing := finding.(existingSizeFinding); existing {
			label = "existing on base"
		}
		w.Printf("\n%s: %s\n", label, finding)
	}
	return w.Err()
}

func sizeFindings(head sizeSnapshot, base *sizeSnapshot, goldenChanged bool) []error {
	violations := scopeFindings(head.uncoveredImports, base)
	for i, metric := range sizeMetrics {
		current, recorded := head.actual[i], head.recorded[i]
		gap := sizeGap(head, i)
		var finding error
		switch {
		case gap > 0:
			finding = fmt.Errorf("R1: %s measured %s, above the recorded ceiling of %s",
				metric.label, formatSize(i, current), formatSize(i, recorded))
		case gap < -50:
			finding = fmt.Errorf("R2: %s: lower the row to %s", metric.label, formatSize(i, current))
		default:
			continue
		}
		if base != nil && gapAlreadyOnBase(gap, sizeGap(*base, i)) {
			finding = existingSizeFinding{finding}
		}
		violations = append(violations, finding)
	}
	if base != nil {
		violations = append(violations, reviewSizeChanges(*base, head, goldenChanged)...)
	}
	return violations
}

func scopeFindings(head []string, base *sizeSnapshot) []error {
	var findings []error
	if len(head) != 0 {
		finding := fmt.Errorf("R4: head: %s", scopeWarning(head))
		if base != nil && !slices.ContainsFunc(head, func(entry string) bool {
			return !slices.Contains(base.uncoveredImports, entry)
		}) {
			finding = existingSizeFinding{finding}
		}
		findings = append(findings, finding)
	}
	if base != nil && len(base.uncoveredImports) != 0 {
		findings = append(findings, existingSizeFinding{fmt.Errorf("R4: base: %s", scopeWarning(base.uncoveredImports))})
	}
	return findings
}

// Compare gaps in hundredths of a line, the precision of the stored measures.
func sizeGap(snapshot sizeSnapshot, metric int) float64 {
	return math.Round((snapshot.actual[metric] - snapshot.recorded[metric]) * 100)
}

func gapAlreadyOnBase(head, base float64) bool {
	if head > 0 {
		return base >= head
	}
	return base <= head
}

func reviewSizeChanges(base, head sizeSnapshot, goldenChanged bool) []error {
	raises := newLedgerRows(base.raises, head.raises)
	removals := newLedgerRows(base.removals, head.removals)
	var violations []error
	if len(raises)+len(base.raises) != len(head.raises) ||
		len(removals)+len(base.removals) != len(head.removals) {
		violations = append(violations, errors.New("R1/R4/R5: review ledgers are append-only"))
	}
	for i := range sizeMetrics {
		violations = append(violations, reviewSizeMetric(i, base, head, goldenChanged, raises)...)
	}
	if head.actual[weightedCRUD] < base.actual[weightedCRUD] && head.actual[clientLines] > base.actual[clientLines] &&
		!hasSizeReason(raises, clientLines, base.actual[clientLines], head.actual[clientLines]) {
		violations = append(violations, fmt.Errorf("R3: provider CRUD dropped while SDK client lines grew; review the transfer in %s", sizeReasons))
	}
	violations = append(violations, reviewCRUDFiles(base, head)...)
	return append(violations, removedTestViolations(base.tests, head.tests, removals)...)
}

func reviewSizeMetric(i int, base, head sizeSnapshot, goldenChanged bool, raises []sizeReason) []error {
	metric := sizeMetrics[i]
	var violations []error
	old, next := base.recorded[i], head.recorded[i]
	if next > old && !hasSizeReason(raises, i, old, next) {
		violations = append(violations, fmt.Errorf("R1: raising %s from %s to %s needs a new reviewed row in %s",
			metric.label, formatSize(i, old), formatSize(i, next), sizeReasons))
	}
	old, next = base.actual[i], head.actual[i]
	// A stale ceiling can leave room for growth without a new ledger gap.
	if next > old && next <= head.recorded[i] && head.recorded[i] <= base.recorded[i] && !hasSizeReason(raises, i, old, next) {
		violations = append(violations, fmt.Errorf("R1: %s grew from %s to %s within the recorded ceiling",
			metric.label, formatSize(i, old), formatSize(i, next)))
	}
	if goldenChanged && next < old && !hasSizeReason(raises, i, old, next) {
		violations = append(violations, fmt.Errorf("R4: %s dropped with a lifecycle golden change; record the reason in %s",
			metric.label, sizeReasons))
	}
	return violations
}

func hasSizeReason(rows []sizeReason, metric int, from, to float64) bool {
	return slices.ContainsFunc(rows, func(row sizeReason) bool {
		return row.metric == metric && row.from == from && row.to == to
	})
}

func newLedgerRows[T comparable](base, head []T) []T {
	var added []T
	for _, row := range head {
		if !slices.Contains(base, row) {
			added = append(added, row)
		}
	}
	return added
}

func removedTestViolations(base, head map[testName]bool, removals []removedTest) []error {
	var missing []string
	for test := range base {
		if !head[test] && !slices.ContainsFunc(removals, func(row removedTest) bool { return row.testName == test }) {
			missing = append(missing, test.pkg+" "+test.name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	slices.Sort(missing)
	return []error{fmt.Errorf("R5: removed tests need new rows in %s: %s", removedTests, strings.Join(missing, ", "))}
}

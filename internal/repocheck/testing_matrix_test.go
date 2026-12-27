package repocheck

// The testing matrix, docs/testing-matrix.md: for every attribute of every
// resource, the tests that import it and change it.
//
// `make testacc` records provider calls in internal/testmatrix, in process
// and in CLI-started binaries. The page depends only on the commit. Upgrades
// aren't on the page: make upgrade-test gates them.
//
// PR acceptance checks the current schema and fresh observations for unlisted
// gaps. The release checks also verify the committed record and page.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	rschema "github.com/hashicorp/terraform-plugin-framework/resource/schema"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

var (
	matrixRecord = flag.String("matrix-record", "",
		"the acceptance or canonical record to check docs/testing-matrix.md against")
	canonicalMatrixRecord = flag.String("canonical-matrix-record", "",
		"the committed record whose matrix cells a fresh acceptance run must match")
	matrixGapsOnly = flag.Bool("matrix-gaps-only", false, "check current coverage gaps without comparing the release record or page")
	updateMatrix   = flag.Bool("update-matrix", false, "rewrite docs/testing-matrix.md and any canonical record from -matrix-record")
)

const (
	matrixPage     = "docs/testing-matrix.md"
	matrixGapsFile = "internal/repocheck/testdata/testing-matrix-gaps.txt"
	// matrixRegenerate is the command that rewrites the page.
	matrixRegenerate = "make testing-matrix"
)

type cell string

const (
	cellImport cell = testmatrix.CellImport
	cellUpdate cell = testmatrix.CellUpdate
)

// pageCells are the cells the page shows and the check gates.
var pageCells = []cell{cellImport, cellUpdate}

// cellKey names one cell: a resource type, an attribute path with nested
// names joined by dots, and the cell. Its string form is the gap list's line.
type cellKey struct {
	Resource string
	Path     string
	Cell     cell
}

func (k cellKey) String() string { return k.Resource + " " + k.Path + " " + string(k.Cell) }

type replaces int

const (
	replacesNever replaces = iota
	replacesSometimes
	replacesAlways
)

// matrixAttr is one attribute, what the schema says about it, and which
// cells it needs. A cell it doesn't need has the reason in whyNoCell.
type matrixAttr struct {
	Path      string
	Kind      string // required, optional, optional+computed, computed, write-only
	Replaces  replaces
	Needs     map[cell]bool
	whyNoCell map[cell]string
}

// matrixResources is every registered resource type, sorted.
func matrixResources(t *testing.T) []string {
	t.Helper()
	ctx := context.Background()
	var out []string
	for _, newResource := range provider.New("test")().Resources(ctx) {
		var md resource.MetadataResponse
		newResource().Metadata(ctx, resource.MetadataRequest{ProviderTypeName: provider.ProviderTypeName}, &md)
		out = append(out, md.TypeName)
	}
	if len(out) == 0 {
		t.Fatal("no resource is registered, so the matrix proves nothing")
	}
	sort.Strings(out)
	return out
}

// matrixAttributes walks a resource's schema, nested attributes and blocks
// included, and says which cells each attribute needs. Import always. Update
// unless it's computed only or always replaced, itself or through a parent.
func matrixAttributes(t *testing.T, resourceType string) []matrixAttr {
	t.Helper()
	s, ok := resourceSchema(resourceType)
	if !ok {
		t.Fatalf("%s isn't registered", resourceType)
	}
	w := &matrixWalk{t: t, resourceType: resourceType}
	w.walk(s.Attributes, s.Blocks, "", replacesNever, true)
	sort.Slice(w.out, func(i, j int) bool { return w.out[i].Path < w.out[j].Path })
	return w.out
}

// matrixWalk gathers one resource's matrix attributes from its schema.
type matrixWalk struct {
	t            *testing.T
	resourceType string
	out          []matrixAttr
}

// walk adds attrs and everything nested in them or in blocks. parent is how
// the enclosing attribute replaces, which its children inherit.
func (w *matrixWalk) walk(attrs map[string]rschema.Attribute, blocks map[string]rschema.Block, prefix string, parent replaces, top bool) {
	for name, a := range attrs {
		r := max(parent, replacementOf(a))
		if top && (name == "region" || name == "project") {
			r = replacesAlways // replaced from ModifyPlan, not a modifier (scope.go)
		}
		m := newMatrixAttr(prefix+name, a, r)
		w.out = append(w.out, m)
		if n, ok := a.(rschema.NestedAttribute); ok {
			obj, ok := n.GetNestedObject().(rschema.NestedAttributeObject)
			if !ok {
				w.t.Fatalf("%s %s: a nested object of type %T", w.resourceType, m.Path, n.GetNestedObject())
			}
			w.walk(obj.Attributes, nil, m.Path+".", r, false)
		}
	}
	for name, b := range blocks {
		nested, nestedBlocks := w.blockContents(b, prefix+name)
		w.walk(nested, nestedBlocks, prefix+name+".", parent, false)
	}
}

// newMatrixAttr is the cells one attribute needs. Import always. Update
// unless it's computed only or always replaced.
func newMatrixAttr(path string, a rschema.Attribute, r replaces) matrixAttr {
	m := matrixAttr{Path: path, Kind: kindOf(a), Replaces: r,
		Needs: map[cell]bool{cellImport: true}, whyNoCell: map[cell]string{}}
	switch {
	case m.Kind == "computed":
		m.whyNoCell[cellUpdate] = "computed only"
	case r == replacesAlways:
		m.whyNoCell[cellUpdate] = "always replaces"
	default:
		m.Needs[cellUpdate] = true
	}
	return m
}

// blockContents is a block's attributes and blocks, as the resource schema
// types they have to be.
func (w *matrixWalk) blockContents(b rschema.Block, path string) (map[string]rschema.Attribute, map[string]rschema.Block) {
	obj := b.GetNestedObject()
	attrs := map[string]rschema.Attribute{}
	for k, v := range obj.GetAttributes() {
		a, ok := v.(rschema.Attribute)
		if !ok {
			w.t.Fatalf("%s %s.%s: an attribute of type %T", w.resourceType, path, k, v)
		}
		attrs[k] = a
	}
	blocks := map[string]rschema.Block{}
	for k, v := range obj.GetBlocks() {
		blk, ok := v.(rschema.Block)
		if !ok {
			w.t.Fatalf("%s %s.%s: a block of type %T", w.resourceType, path, k, v)
		}
		blocks[k] = blk
	}
	return attrs, blocks
}

func kindOf(a rschema.Attribute) string {
	switch {
	case a.IsWriteOnly():
		return "write-only"
	case a.IsRequired():
		return "required"
	case a.IsOptional() && a.IsComputed():
		return "optional+computed"
	case a.IsOptional():
		return "optional"
	default:
		return "computed"
	}
}

// replacementOf reads the RequiresReplace family off an attribute's plan
// modifiers, the way the provider's own docs writer does (schema_docs.go).
// The unconditional one always replaces. One with a condition replaces
// sometimes.
func replacementOf(a rschema.Attribute) replaces {
	f := reflect.ValueOf(a).FieldByName("PlanModifiers")
	if !f.IsValid() || f.Kind() != reflect.Slice {
		return replacesNever
	}
	r := replacesNever
	for i := range f.Len() {
		m := f.Index(i).Interface()
		if !provider.IsReplacementModifier(m) {
			continue
		}
		desc := ""
		if d, ok := m.(interface{ Description(context.Context) string }); ok {
			desc = d.Description(context.Background())
		}
		if desc == "" || strings.HasPrefix(desc, "If the value of this attribute changes, Terraform will destroy") {
			return replacesAlways
		}
		r = replacesSometimes
	}
	return r
}

// source is one test that covers a cell. how is "update" or "replace" for a
// change to an attribute that sometimes replaces, and empty otherwise.
type source struct {
	name string
	how  map[string]bool
}

// coverage is the sources behind each cell.
type coverage map[cellKey]map[string]*source

func (c coverage) add(k cellKey, name, how string) {
	if c[k] == nil {
		c[k] = map[string]*source{}
	}
	s := c[k][name]
	if s == nil {
		s = &source{name: name, how: map[string]bool{}}
		c[k][name] = s
	}
	if how != "" {
		s.how[how] = true
	}
}

func (c coverage) names(k cellKey) []string {
	var out []string
	for n := range c[k] {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// readRecord turns the record into coverage for the cells the schema needs.
// A recorded update to a computed attribute is the platform moving it, so it
// fills no cell, and a replacement counts as a change only to an attribute that
// sometimes replaces. unnamed is the cells recorded from a test the recorder
// couldn't name.
func readRecord(file string, attrs map[string][]matrixAttr) (cov coverage, unnamed []string, err error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, nil, fmt.Errorf("reading the matrix record: %w", err)
	}
	defer func() { _ = f.Close() }()
	byPath := attrsByPath(attrs)
	cov = coverage{}
	var skipped []string
	seenUnnamed := map[string]bool{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	lines, finished := 0, false
	for sc.Scan() {
		lines++
		var l testmatrix.Line
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			return nil, nil, fmt.Errorf("%s line %d: %w", file, lines, err)
		}
		if l.Cell == testmatrix.CellFinished {
			finished = true
			continue
		}
		if l.Cell == testmatrix.CellSkipped {
			skipped = append(skipped, fmt.Sprintf("%s (%s)", l.Test, l.Why))
			continue
		}
		if l.Test == testmatrix.UnknownTest {
			seenUnnamed[l.Resource] = true
			continue
		}
		if a, ok := byPath[l.Resource+" "+l.Path]; ok {
			cov.addRecorded(l, a)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, nil, err
	}
	if lines == 0 {
		return nil, nil, fmt.Errorf("%s is empty, so the suite recorded nothing. Did it run with -matrix-record?", file)
	}
	if !finished {
		return nil, nil, errors.New(unfinished(file, skipped))
	}
	return cov, slices.Sorted(maps.Keys(seenUnnamed)), nil
}

// attrsByPath indexes every resource's attributes by "<type> <path>".
func attrsByPath(attrs map[string][]matrixAttr) map[string]matrixAttr {
	byPath := map[string]matrixAttr{}
	for typ, as := range attrs {
		for _, a := range as {
			byPath[typ+" "+a.Path] = a
		}
	}
	return byPath
}

// addRecorded counts one recorded line toward the cell it fills, if any. A
// replacement counts as a change only to an attribute that sometimes
// replaces, and the cell says which change it saw.
func (c coverage) addRecorded(l testmatrix.Line, a matrixAttr) {
	k, how := cell(l.Cell), ""
	switch {
	case k == testmatrix.CellReplace && a.Replaces == replacesSometimes:
		k, how = cellUpdate, "replace"
	case k == cellUpdate && a.Replaces == replacesSometimes:
		how = "update"
	}
	if a.Needs[k] {
		c.add(cellKey{l.Resource, l.Path, k}, l.Test, how)
	}
}

// unfinished says why a record with no finished line isn't the suite's.
func unfinished(file string, skipped []string) string {
	if len(skipped) > 0 {
		return fmt.Sprintf("%s isn't the whole suite's, since tests skipped: %s. "+
			"Run make testacc where none of them skips", file, strings.Join(skipped, ", "))
	}
	return fmt.Sprintf("%s has no %q line: the run that wrote it failed, ran only some tests or stopped early, "+
		"so its cells aren't the suite's. Run make testacc", file, testmatrix.CellFinished)
}

// parseGaps reads the gap list: one cell per line, as cellKey writes it, with
// # comments and blank lines. It takes only the page's cells: an upgrade
// isn't a cell, so a gap line for it would excuse nothing.
func parseGaps(text string) (map[cellKey]bool, error) {
	gaps := map[cellKey]bool{}
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 3 || !slices.Contains(pageCells, cell(f[2])) {
			return nil, fmt.Errorf("%s line %d: want `<resource> <attribute path> <import|update>`, got %q. "+
				"An upgrade takes no gap line: make upgrade-test gates upgrades",
				matrixGapsFile, i+1, line)
		}
		gaps[cellKey{f[0], f[1], cell(f[2])}] = true
	}
	return gaps, nil
}

// matrixProblems is the check, over the page's cells.
func matrixProblems(attrs map[string][]matrixAttr, cov coverage, gaps map[cellKey]bool, unnamed []string) []string {
	var problems []string
	for _, r := range unnamed {
		problems = append(problems, fmt.Sprintf("a provider binary recorded %s cells without being told its test: "+
			"append matrixTestEnv(t) to the environment of the command that runs it", r))
	}
	needed := neededCells(attrs)
	for k := range needed {
		tests := cov.names(k)
		if len(tests) == 0 && !gaps[k] {
			problems = append(problems, fmt.Sprintf("%s: no test covers it and %s doesn't list it. "+
				"Write a test that does, or add the line `%s` there", k, matrixGapsFile, k))
		}
	}
	sort.Strings(problems)
	return problems
}

// neededCells is every page cell the schema needs.
func neededCells(attrs map[string][]matrixAttr) map[cellKey]bool {
	needed := map[cellKey]bool{}
	for typ, as := range attrs {
		for _, a := range as {
			for _, c := range pageCells {
				if a.Needs[c] {
					needed[cellKey{typ, a.Path, c}] = true
				}
			}
		}
	}
	return needed
}

// sourceNames is a covered cell's text: its sources, and for an attribute
// that sometimes replaces, which change each one saw.
func sourceNames(cov coverage, k cellKey) string {
	var names []string
	for _, n := range cov.names(k) {
		s := cov[k][n]
		text := "`" + n + "`"
		if len(s.how) > 0 {
			var how []string
			for _, h := range []string{"update", "replace"} {
				if s.how[h] {
					how = append(how, h)
				}
			}
			text += " (" + strings.Join(how, " and ") + ")"
		}
		names = append(names, text)
	}
	return strings.Join(names, ", ")
}

// renderMatrix writes the page.
func renderMatrix(types []string, attrs map[string][]matrixAttr, cov coverage, gaps map[cellKey]bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, `# Testing matrix

Generated by `+"`%s`"+`. Don't edit it by hand.

For every attribute of every resource, this page names the acceptance tests that import it and change it. No test declares what it covers. The acceptance suite runs with a recorder around the provider, in process and in the built binary the CLI tests run, and the recorder writes down what each test made the provider do. `+"`make testacc`"+` checks for uncovered cells in a fresh run. Release CI compares fresh observations with the committed record and this page. The page depends only on the commit, so a new release tag changes nothing here.

Upgrades aren't on this page. `+"`make upgrade-test`"+` is what gates them: state the previous published release wrote has to plan empty under this build.

How to read a row:

- Import names the tests whose plan right after an import keeps the imported value of the attribute.
- Update names the tests that change the attribute in their configuration and plan the change in place. For an attribute that sometimes replaces, a test that plans a replacement for the change counts too, and the cell says which it saw.
- gap means no test covers the cell yet. Each gap is a line in `+"`%s`"+`. Once a test covers it, the check fails until the line goes.
- n/a means the cell can't happen. A computed attribute isn't set by configuration, and one that always replaces has no update.

`, matrixRegenerate, matrixGapsFile)

	b.WriteString("| Resource | Attributes | Cells | Covered | Gaps |\n| --- | --- | --- | --- | --- |\n")
	totals := [4]int{}
	for _, typ := range types {
		n := summaryCounts(typ, attrs[typ], cov)
		for i := range n {
			totals[i] += n[i]
		}
		fmt.Fprintf(&b, "| [`%s`](#%s) | %d | %d | %d | %d |\n", typ, typ, n[0], n[1], n[2], n[3])
	}
	fmt.Fprintf(&b, "| All | %d | %d | %d | %d |\n", totals[0], totals[1], totals[2], totals[3])

	changesText := map[replaces]string{replacesNever: "in place", replacesSometimes: "sometimes replaces", replacesAlways: "replaces"}
	for _, typ := range types {
		fmt.Fprintf(&b, "\n## %s\n\n| Attribute | Kind | Changes | Import | Update |\n| --- | --- | --- | --- | --- |\n", typ)
		for _, a := range attrs[typ] {
			changes := changesText[a.Replaces]
			if a.Kind == "computed" {
				changes = "n/a"
			}
			row := []string{"`" + a.Path + "`", a.Kind, changes}
			for _, c := range pageCells {
				row = append(row, cellText(a, c, cellKey{typ, a.Path, c}, cov, gaps))
			}
			b.WriteString("| " + strings.Join(row, " | ") + " |\n")
		}
	}
	return b.String()
}

// summaryCounts is one summary row's numbers: attributes, cells, covered and
// gaps.
func summaryCounts(typ string, attrs []matrixAttr, cov coverage) [4]int {
	n := [4]int{len(attrs), 0, 0, 0}
	for _, a := range attrs {
		for _, c := range pageCells {
			if !a.Needs[c] {
				continue
			}
			n[1]++
			if len(cov[cellKey{typ, a.Path, c}]) > 0 {
				n[2]++
			} else {
				n[3]++
			}
		}
	}
	return n
}

// cellText is what one cell of an attribute's row says.
func cellText(a matrixAttr, c cell, k cellKey, cov coverage, gaps map[cellKey]bool) string {
	switch {
	case !a.Needs[c]:
		return "n/a (" + a.whyNoCell[c] + ")"
	case len(cov[k]) > 0:
		return sourceNames(cov, k)
	case gaps[k]:
		return "**gap**"
	default:
		return "**missing**"
	}
}

// pageDiff is the lines only one side has, in order, for a failure message.
func pageDiff(committed, generated string) string {
	have := map[string]int{}
	for _, l := range strings.Split(committed, "\n") {
		have[l]++
	}
	want := map[string]int{}
	for _, l := range strings.Split(generated, "\n") {
		want[l]++
	}
	var out []string
	for _, l := range strings.Split(committed, "\n") {
		if want[l] == 0 {
			out = append(out, "- "+l)
		}
	}
	for _, l := range strings.Split(generated, "\n") {
		if have[l] == 0 {
			out = append(out, "+ "+l)
		}
	}
	return strings.Join(out, "\n")
}

// matrixInputs is what the check reads: every resource type, its attributes,
// and the record's coverage.
func matrixInputs(t *testing.T) (types []string, attrs map[string][]matrixAttr, record string) {
	t.Helper()
	types = matrixResources(t)
	attrs = map[string][]matrixAttr{}
	for _, typ := range types {
		attrs[typ] = matrixAttributes(t, typ)
	}
	record, err := filepath.Abs(*matrixRecord)
	if err != nil {
		t.Fatal(err)
	}
	return types, attrs, record
}

func TestTheTestingMatrixIsCurrent(t *testing.T) {
	if *matrixRecord == "" {
		t.Skip("no -matrix-record: testacc and testing-matrix-check supply one")
	}
	root := repoRoot(t)
	types, attrs, record := matrixInputs(t)
	cov, unnamed, err := readRecord(record, attrs)
	if err != nil {
		t.Fatal(err)
	}
	gapText, err := os.ReadFile(filepath.Join(root, matrixGapsFile))
	if err != nil {
		t.Fatalf("reading the gap list: %v", err)
	}
	gaps, err := parseGaps(string(gapText))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range matrixProblems(attrs, cov, gaps, unnamed) {
		t.Error(p)
	}

	if t.Failed() || *matrixGapsOnly {
		return
	}
	if canonical := *canonicalMatrixRecord; canonical != "" {
		checkCanonicalRecord(t, root, record, canonical, attrs, cov)
		if *updateMatrix {
			writeCurrentGaps(t, root, string(gapText), neededCells(attrs), cov)
		}
	}
	page := renderMatrix(types, attrs, cov, gaps)
	file := filepath.Join(root, matrixPage)
	if *updateMatrix {
		if err := os.WriteFile(file, []byte(page), 0o644); err != nil { //nolint:gosec // a committed doc, readable by all
			t.Fatal(err)
		}
		return
	}
	committed, readErr := os.ReadFile(file)
	if readErr != nil {
		t.Fatalf("%s: %v. Run `%s` and commit it", matrixPage, readErr, matrixRegenerate)
	}
	if string(committed) != page {
		t.Errorf("%s isn't what this run saw. Run `%s` and commit it. What changed:\n%s",
			matrixPage, matrixRegenerate, pageDiff(string(committed), page))
	}
}

func writeCurrentGaps(t *testing.T, root, text string, needed map[cellKey]bool, cov coverage) {
	t.Helper()
	var current strings.Builder
	for line := range strings.SplitAfterSeq(text, "\n") {
		gaps, err := parseGaps(line)
		if err != nil {
			t.Fatal(err)
		}
		keep := true
		for key := range gaps {
			keep = needed[key] && len(cov[key]) == 0
		}
		if keep {
			current.WriteString(line)
		}
	}
	if current.String() != text {
		if err := os.WriteFile(filepath.Join(root, matrixGapsFile), []byte(current.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func checkCanonicalRecord(t *testing.T, root, record, canonical string, attrs map[string][]matrixAttr, fresh coverage) {
	t.Helper()
	if !filepath.IsAbs(canonical) {
		canonical = filepath.Join(root, canonical)
	}
	if *updateMatrix {
		raw, err := os.ReadFile(record) //nolint:gosec // the acceptance record this test was given
		if err != nil {
			t.Fatal(err)
		}
		if writeErr := os.WriteFile(canonical, raw, 0o644); writeErr != nil { //nolint:gosec // a committed record, readable by all
			t.Fatal(writeErr)
		}
		return
	}
	committed, unnamed, err := readRecord(canonical, attrs)
	if err != nil {
		t.Fatal(err)
	}
	if len(unnamed) != 0 {
		t.Fatalf("%s lists unnamed tests for %v", canonical, unnamed)
	}
	// Compare the evidence the matrix publishes. Raw facts can include
	// computed fields and attributes that the schema never updates in place.
	if !reflect.DeepEqual(fresh, committed) {
		t.Errorf("fresh acceptance coverage differs from %s. Run make testing-matrix and commit the record and page", canonical)
	}
}

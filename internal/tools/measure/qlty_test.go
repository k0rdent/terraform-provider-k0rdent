package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"
)

func scanQltyFixture(t *testing.T, name string, body []byte) qltyFindings {
	t.Helper()
	positions := token.NewFileSet()
	file, err := parser.ParseFile(positions, name, body, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	return defaultQltyThresholds().scan(file, positions.File(file.Pos()), body)
}

func TestQltyFunctionParameters(t *testing.T) {
	source := `package fixture
type T int
func (T) below(a, b, c int, d int, e int, f int, g ...int) {}
//nolint
func (T) at(a, b int, c int, d int, e int, f int, g ...int) {}
func above(int, int, int, int, int, int, ...int) {}
var _ = func(a int, b int, c int, d int, e int, f int, g int) {}
type callback func(int, int, int, int, int, int, int)
`
	findings := scanQltyFixture(t, "fixture.go", []byte(source))[functionParameters]
	var lines, counts []int
	for _, finding := range findings {
		lines = append(lines, finding.start.Line)
		counts = append(counts, finding.count)
	}
	if !slices.Equal(lines, []int{5, 6}) || !slices.Equal(counts, []int{6, 7}) {
		t.Fatalf("parameter findings at lines %v with counts %v, want lines [5 6] and counts [6 7]", lines, counts)
	}
}

func TestQltyBooleanLogic(t *testing.T) {
	source := `package fixture
var below = a && b && c && d
var at = a || b && c && d && e
var above = a && b && c && d && e && f
var separate = (a && b && c) || (d && e && f)
var nested = a || !(b && f(c && d && e))
var bitwise = a | b & c | d & e | f
`
	findings := scanQltyFixture(t, "fixture.go", []byte(source))[booleanLogic]
	var ranges [][3]int
	for _, f := range findings {
		ranges = append(ranges, [3]int{f.start.Line, f.start.Column, f.end.Column})
	}
	want := [][3]int{{3, 15, 21}, {4, 13, 24}, {6, 28, 34}}
	if !slices.Equal(ranges, want) {
		t.Fatalf("boolean finding ranges = %v, want %v", ranges, want)
	}
}

func TestQltyFileComplexity(t *testing.T) {
	// This fragment scores 14 before the independent conditionals. The
	// repeated && run counts once across the initializer and first function.
	const source = `package fixture
var _ = a && b
func first() {
	if a && b {
		for range xs { if a || b { break }; break outer }
	} else if c {} else {}
	_ = func() { switch x { case 1: }; first() }
}
func second() {
`
	for _, tc := range []struct{ extra, want int }{{35, 0}, {36, 50}, {37, 51}} {
		body := source + strings.Repeat("if true {}\n", tc.extra) + "}\n"
		findings := scanQltyFixture(t, "fixture.go", []byte(body))[fileComplexity]
		var got int
		for _, finding := range findings {
			got += finding.count
		}
		if got != tc.want {
			t.Errorf("file complexity with %d additional conditions = %v, want %d", tc.extra, findings, tc.want)
		}
	}
}

func TestQltyRecursiveCallWithOneArgument(t *testing.T) {
	const name = "testdata/qlty/single_argument.go"
	file, err := parser.ParseFile(token.NewFileSet(), name, readQltyReference(t, name), parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var score qltyComplexity
	ast.Walk(qltyScope{complexity: &score}, file)
	if score.count != 2 {
		t.Fatalf("file complexity = %d, want one point each for the if and the recursive call", score.count)
	}
}

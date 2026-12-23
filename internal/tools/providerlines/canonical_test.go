package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

func TestCensusCountsOperationsAcrossStatementAndLiteralLayouts(t *testing.T) {
	t.Parallel()
	const separate = `package provider
func Create() {
	out.id = id
	out.region = region
	var rows []row
	id, region := lookup(), currentRegion()
	item := row{id: id}
	rows = append(rows, item)
}
`
	const merged = `package provider
func Create() {
	out.id, out.region = id, region
	rows, id, region := []row{}, lookup(), currentRegion()
	rows = append(rows, row{id: id})
}
`
	const field = `package provider
func Create() {
	out.id, out.region = id, region
	rows, id, region := []row{}, lookup(), currentRegion()
	rows = append(rows, row{id: id, region: region})
}
`
	const target = `package provider
func Create() {
	out.id, out.region, out.active = id, region, active
	rows, id, region := []row{}, lookup(), currentRegion()
	rows = append(rows, row{id: id})
}
`
	count := func(source string) syntaxMeasurement {
		return countCanonicalFixture(t, "provider.go", []byte(source))
	}
	want := count(separate)
	if got := count(merged); got != want {
		t.Errorf("merging assignments and inlining a literal changed counts: %+v -> %+v", want, got)
	}
	for name, source := range map[string]string{"literal field": field, "assignment target": target} {
		if got := count(source); got.code <= want.code || got.raw <= want.raw || got.owners[resource] <= want.owners[resource] {
			t.Errorf("adding the %s must increase code, raw CRUD and weighted CRUD: %+v -> %+v", name, want, got)
		}
	}
}

func countCanonicalFixture(t *testing.T, name string, code []byte) syntaxMeasurement {
	t.Helper()
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, name, code, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	ownership := []shares{{1}, {0.5, 0.5}, {}, {0.25, 0.25, 0.5}, {0, 1}}
	var reached []reachableBody
	for node := range ast.Preorder(file) {
		if functionBlock(node) != nil {
			span := sourceSpan(set.File(file.Pos()), node)
			reached = append(reached, reachableBody{span.start, span.end, ownership[len(reached)%len(ownership)]})
		}
	}
	counts, err := measureSyntax(set, file, reached)
	if err != nil {
		t.Fatal(err)
	}
	return counts
}

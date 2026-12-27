package main

import (
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

func TestSyntaxUnitsUseClosureOwnershipAndCountEachNodeOnce(t *testing.T) {
	t.Parallel()
	const source = `package provider
func Create() {

	callback(func() {
		wait()
	})
}
func guard() {}; func shared() {}
`
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, "provider.go", source, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	call, guard, shared := strings.Index(source, "func()"), strings.Index(source, "func guard"), strings.Index(source, "func shared")
	bodies := []reachableBody{
		{start: strings.Index(source, "func Create"), end: guard - 1, owners: shares{1}},
		{start: call, end: strings.Index(source, "})") + 1, owners: shares{0.5, 0.25}},
		{start: guard, end: shared - 2},
		{start: shared, end: len(source) - 1, owners: shares{0.25, 0.5}},
	}
	got, err := measureSyntax(set, file, bodies)
	if err != nil {
		t.Fatal(err)
	}
	if want := (ownedUnits{4, shares{3.5, 0.25}}); got.ownedUnits != want {
		t.Fatalf("reachable units = %+v, want %+v", got.ownedUnits, want)
	}
}

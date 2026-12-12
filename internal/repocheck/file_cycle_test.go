package repocheck

import (
	"go/token"
	"go/types"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

// maxProviderFileCycle is the most files in internal/provider that may reach
// each other through the names, fields and methods they use. A file that uses
// something another file declares depends on it, and files that all reach
// each other can only be read, changed and tested together. Lower it when the
// cycle shrinks. Raise it only for a reason a reviewer agrees to.
const maxProviderFileCycle = 10

// TestProviderFileCycleHasNotGrown fails when the largest group of
// internal/provider files that all reach each other grows past
// maxProviderFileCycle, or shrinks below it so the ceiling can come down.
func TestProviderFileCycleHasNotGrown(t *testing.T) {
	cycle := largestFileCycle(t, filepath.Join(repoRoot(t), "internal", "provider"))
	switch {
	case len(cycle) > maxProviderFileCycle:
		t.Errorf("%d files in internal/provider reach each other, more than the %d maxProviderFileCycle allows. "+
			"A name a shared file uses from a resource's file pulls the two together: move the name to the shared file, "+
			"or pass it in. The files: %s", len(cycle), maxProviderFileCycle, strings.Join(cycle, " "))
	case len(cycle) < maxProviderFileCycle:
		t.Errorf("%d files in internal/provider reach each other, fewer than maxProviderFileCycle. Lower it to %d.",
			len(cycle), len(cycle))
	}
}

// TestLargestFileCycleSeesACycle shows the measure tells a cycle from a chain,
// and sees a method call through a value as a use of the method's file.
func TestLargestFileCycleSeesACycle(t *testing.T) {
	chain := map[string]string{
		"go.mod": "module example.com/p\n\ngo 1.26\n",
		"a.go":   "package p\n\nfunc a() { b() }\n",
		"b.go":   "package p\n\nfunc b() { c() }\n",
		"c.go":   "package p\n\nfunc c() {}\n",
		// Test files use names but never count as declaring them.
		"c_test.go": "package p\n\nfunc d() { a() }\n",
	}
	if got := largestFileCycle(t, writeTree(t, chain)); len(got) != 1 {
		t.Errorf("a chain has a cycle of %v, want one file", got)
	}
	chain["c.go"] = "package p\n\nfunc c() { a() }\n"
	if got := largestFileCycle(t, writeTree(t, chain)); !slices.Equal(got, []string{"a.go", "b.go", "c.go"}) {
		t.Errorf("a ring has a cycle of %v, want a.go b.go c.go", got)
	}
	// a.go names nothing m.go declares. It only calls m on the value b
	// returns, so the call is what ties it to m.go.
	method := map[string]string{
		"go.mod": "module example.com/p\n\ngo 1.26\n",
		"a.go":   "package p\n\nfunc a() { b().m() }\n",
		"b.go":   "package p\n\ntype T struct{}\n\nfunc b() T { return T{} }\n",
		"m.go":   "package p\n\nfunc (T) m() { a() }\n",
	}
	if got := largestFileCycle(t, writeTree(t, method)); !slices.Equal(got, []string{"a.go", "m.go"}) {
		t.Errorf("a method call back has a cycle of %v, want a.go m.go", got)
	}
}

// largestFileCycle returns the files of the package in dir's largest group
// that all reach each other, sorted. File A reaches file B when A uses a name
// B declares, selects a field or method B declares, or declares a method on a
// type B declares. Type information finds the declaration behind a call
// through a value, which the syntax alone can't. Test files are left out.
func largestFileCycle(t *testing.T, dir string) []string {
	t.Helper()
	cfg := &packages.Config{
		Dir:  dir,
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
	}
	pkgs, err := packages.Load(cfg, ".")
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 1 || packages.PrintErrors(pkgs) > 0 {
		t.Fatalf("load %s: want one package that type-checks, got %d", dir, len(pkgs))
	}
	p := pkgs[0]
	files := map[string]bool{}
	for _, f := range p.Syntax {
		files[filepath.Base(p.Fset.File(f.Pos()).Name())] = true
	}
	uses := fileUses(p, files)
	return largestStronglyConnected(slices.Sorted(maps.Keys(files)), uses)
}

func fileUses(p *packages.Package, files map[string]bool) map[string][]string {
	uses := map[string][]string{}
	add := func(at token.Pos, obj types.Object) {
		if obj == nil || obj.Pkg() != p.Types || !obj.Pos().IsValid() {
			return
		}
		from := filepath.Base(p.Fset.Position(at).Filename)
		to := filepath.Base(p.Fset.Position(obj.Pos()).Filename)
		if to != from && files[to] && !slices.Contains(uses[from], to) {
			uses[from] = append(uses[from], to)
		}
	}
	for id, obj := range p.TypesInfo.Uses {
		add(id.Pos(), obj)
	}
	for sel, s := range p.TypesInfo.Selections {
		add(sel.Pos(), s.Obj())
	}
	for id, obj := range p.TypesInfo.Defs {
		add(id.Pos(), receiverTypeDeclaration(obj))
	}
	return uses
}

func receiverTypeDeclaration(obj types.Object) types.Object {
	fn, ok := obj.(*types.Func)
	if !ok || fn.Signature().Recv() == nil {
		return nil
	}
	recv := fn.Signature().Recv().Type()
	if ptr, ok := recv.(*types.Pointer); ok {
		recv = ptr.Elem()
	}
	if named, ok := recv.(*types.Named); ok {
		return named.Obj()
	}
	return nil
}

// largestStronglyConnected is Tarjan's algorithm over nodes and their edges,
// returning the largest component sorted.
func largestStronglyConnected(nodes []string, edges map[string][]string) []string {
	index := map[string]int{}
	low := map[string]int{}
	onStack := map[string]bool{}
	var stack, largest []string
	var visit func(string)
	visit = func(v string) {
		index[v] = len(index)
		low[v] = index[v]
		stack = append(stack, v)
		onStack[v] = true
		for _, w := range edges[v] {
			if _, seen := index[w]; !seen {
				visit(w)
				low[v] = min(low[v], low[w])
			} else if onStack[w] {
				low[v] = min(low[v], index[w])
			}
		}
		if low[v] != index[v] {
			return
		}
		var group []string
		stack, group = popFileComponent(stack, onStack, v)
		if len(group) > len(largest) {
			largest = group
		}
	}
	for _, v := range nodes {
		if _, seen := index[v]; !seen {
			visit(v)
		}
	}
	slices.Sort(largest)
	return largest
}

func popFileComponent(stack []string, onStack map[string]bool, root string) (remaining, group []string) {
	for {
		w := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		onStack[w] = false
		group = append(group, w)
		if w == root {
			break
		}
	}
	return stack, group
}

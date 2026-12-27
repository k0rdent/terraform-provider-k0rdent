package provider

import (
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// TestAFailedWaitKeepsEveryKindInState covers a failed create wait. This covers every path
// at once, an update or a read included, by reading the type-checked source:
//
//   - a DELETE is sent only from code that a resource's Delete alone reaches,
//     and a cluster cancel only from code that a Delete or an action's Invoke
//     alone reaches. An action runs only when a configuration invokes it by
//     name, so the cancel action is the user asking, as a destroy is,
//   - a request body that empties a list with a literal, the way a destroy
//     detaches a file store's consumers or a VPC's security groups, is sent
//     only from that same code,
//   - nothing in the package calls a resource's Delete but another Delete,
//     the replacement guard's handing the destroy on, so Terraform's destroy
//     is the only way in,
//   - a resource leaves state, by RemoveResource only from code its Read
//     alone reaches, and by assigning its state or the state's Raw only from
//     code its Read, Create or Delete alone reaches.
//
// So no wait, failed or not, can reach any of them from an update. What it
// can't see is a list emptied by a value built at run time, such as a plan
// with no consumers, because that's also how an update rightly detaches.
func TestOnlyADestroyDeletesOrCancels(t *testing.T) {
	found, offenders := destroyRule(checkedProvider(t))
	t.Logf("sites checked: %v", found)
	for _, want := range []string{"a delete or cancel", "a literal empty list"} {
		if found[want] == 0 {
			t.Fatalf("found no %s at all, so this test is reading the wrong source", want)
		}
	}
	if len(offenders) > 0 {
		t.Errorf("only a destroy may delete, cancel or detach everything, nothing may call a "+
			"resource's Delete, and only a read, create or destroy may drop a resource from state:\n  %s",
			strings.Join(offenders, "\n  "))
	}
}

const (
	clientPackage     = "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	frameworkResource = "github.com/hashicorp/terraform-plugin-framework/resource"
	frameworkState    = "github.com/hashicorp/terraform-plugin-framework/tfsdk"
	frameworkAction   = "github.com/hashicorp/terraform-plugin-framework/action"
)

// destructiveClientCall matches generated and typed client functions that
// send a delete or cancel, or build the request for one.
var destructiveClientCall = regexp.MustCompile(`^(New)?(Delete|CancelCluster)\w*$`)

// cancelClientCall is the part of destructiveClientCall that cancels rather
// than deletes, which an action may reach too.
var cancelClientCall = regexp.MustCompile(`^(New)?CancelCluster\w*$`)

// checkedPackage is this package's non-test source, type-checked, so a name
// is matched on what it refers to rather than on how it's spelled.
type checkedPackage struct {
	fset  *token.FileSet
	files []*ast.File
	info  *types.Info
	pkg   *types.Package
}

// checkedProvider type-checks every non-test file in this package against the
// export data `go list` builds for its imports.
func checkedProvider(t *testing.T) checkedPackage {
	t.Helper()
	out, err := exec.Command("go", "list", "-export", "-deps",
		"-f", "{{if .Export}}{{.ImportPath}}={{.Export}}{{end}}", ".").Output()
	if err != nil {
		var failed *exec.ExitError
		if errors.As(err, &failed) {
			t.Fatalf("list the export data for this package's imports: %v\n%s", err, failed.Stderr)
		}
		t.Fatalf("list the export data for this package's imports: %v", err)
	}
	exports := map[string]string{}
	for line := range strings.Lines(string(out)) {
		if importPath, file, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			exports[importPath] = file
		}
	}

	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	c := checkedPackage{fset: token.NewFileSet()}
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, parseErr := parser.ParseFile(c.fset, p, nil, 0)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		c.files = append(c.files, f)
	}
	c.info = destroyRuleTypeInfo()
	conf := types.Config{Importer: importer.ForCompiler(c.fset, "gc", func(importPath string) (io.ReadCloser, error) {
		file, ok := exports[importPath]
		if !ok {
			return nil, fmt.Errorf("go list built no export data for %s", importPath)
		}
		return os.Open(file)
	})}
	c.pkg, err = conf.Check("github.com/k0rdent/terraform-provider-k0rdent/internal/provider", c.fset, c.files, c.info)
	if err != nil {
		t.Fatalf("type-check this package: %v", err)
	}
	return c
}

func destroyRuleTypeInfo() *types.Info {
	return &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Instances:  map[*ast.Ident]types.Instance{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
}

// entryPoint names the framework method fn is, such as "Delete" for a
// resource's Delete, by its receiver and request type rather than by its
// name alone, or answers "" when it is no such method.
func entryPoint(obj types.Object) string {
	fn, ok := obj.(*types.Func)
	if !ok {
		return ""
	}
	sig := fn.Signature()
	if sig.Recv() != nil && translatesState(fn.Name(), sig) {
		return fn.Name()
	}
	if sig.Recv() == nil || sig.Params().Len() != 3 {
		return ""
	}
	if fn.Name() == "Invoke" && isNamed(sig.Params().At(1).Type(), frameworkAction, "InvokeRequest") {
		return "Invoke"
	}
	if !isNamed(sig.Params().At(1).Type(), frameworkResource, fn.Name()+"Request") {
		return ""
	}
	return fn.Name()
}

// translatesState says whether a method is a resource's UpgradeState or
// MoveState. Those hand the framework the functions that carry an older or
// another type's state over, so the functions run from them and nowhere else.
func translatesState(name string, sig *types.Signature) bool {
	if sig.Results().Len() != 1 {
		return false
	}
	switch t := sig.Results().At(0).Type().(type) {
	case *types.Map:
		return name == "UpgradeState" && isNamed(t.Elem(), frameworkResource, "StateUpgrader")
	case *types.Slice:
		return name == "MoveState" && isNamed(t.Elem(), frameworkResource, "StateMover")
	}
	return false
}

func isNamed(t types.Type, pkg, name string) bool {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	named, ok := t.(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == pkg && named.Obj().Name() == name
}

// callGraph maps each function, and each package-level variable, to the
// functions and variables that mention it. A variable counts because a
// function literal stored in one runs wherever the variable is mentioned.
type callGraph map[types.Object]map[types.Object]bool

func (g callGraph) add(target, caller types.Object) {
	if g[target] == nil {
		g[target] = map[types.Object]bool{}
	}
	g[target][caller] = true
}

// reachedOnlyFrom says whether every way into obj starts at one of the named
// entry points. Anything nothing mentions, an Update for one, isn't.
func (g callGraph) reachedOnlyFrom(obj types.Object, entries ...string) bool {
	seen := map[types.Object]bool{}
	var walk func(types.Object) bool
	walk = func(n types.Object) bool {
		if slices.Contains(entries, entryPoint(n)) {
			return true
		}
		if seen[n] || len(g[n]) == 0 {
			return false
		}
		// Reject cycles on this path, but visit a shared caller again on
		// each independent path through the graph.
		seen[n] = true
		defer delete(seen, n)
		for from := range g[n] {
			if !walk(from) {
				return false
			}
		}
		return true
	}
	return walk(obj)
}

// scanPackage walks every declaration in c once. Every reachability rule
// builds its graph here, so each one follows interface calls the same way.
func scanPackage(c checkedPackage) *destroyRuleScan {
	scan := &destroyRuleScan{
		source: c, graph: callGraph{},
		receivers: concreteReceivers(c), dispatch: map[interfaceMethod][]*types.Func{},
	}
	for _, file := range c.files {
		for _, decl := range file.Decls {
			scan.visitDeclaration(decl)
		}
	}
	return scan
}

// destroyRule walks the package once and answers how many of each kind of
// site it found, and every site outside what's allowed to reach it.
func destroyRule(c checkedPackage) (map[string]int, []string) {
	scan := scanPackage(c)

	found := map[string]int{}
	var offenders []string
	for _, s := range scan.sites {
		found[s.kind]++
		if s.allowed != nil && scan.graph.reachedOnlyFrom(s.owner, s.allowed...) {
			continue
		}
		offenders = append(offenders, fmt.Sprintf("%s: %s in %s", c.fset.Position(s.at), s.kind, describe(s.owner)))
	}
	sort.Strings(offenders)
	return found, offenders
}

type destroySite struct {
	kind    string
	owner   types.Object
	at      token.Pos
	allowed []string // nil means nowhere
}

type destroyRuleScan struct {
	source    checkedPackage
	graph     callGraph
	sites     []destroySite
	receivers []*types.Named
	dispatch  map[interfaceMethod][]*types.Func
}

func (scan *destroyRuleScan) visitDeclaration(decl ast.Decl) {
	switch decl := decl.(type) {
	case *ast.FuncDecl:
		if decl.Body != nil {
			scan.visit(scan.source.info.Defs[decl.Name], decl.Body)
		}
	case *ast.GenDecl:
		for _, spec := range decl.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, value := range vs.Values {
				name := vs.Names[min(i, len(vs.Names)-1)]
				scan.visit(scan.source.info.Defs[name], value)
			}
		}
	}
}

// A DELETE named in a case or compared directly only classifies a request.
func classificationIdentifiers(root ast.Node) map[*ast.Ident]bool {
	found := map[*ast.Ident]bool{}
	ast.Inspect(root, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CaseClause:
			markCaseIdentifiers(found, n)
		case *ast.BinaryExpr:
			markComparedSelectors(found, n)
		}
		return true
	})
	return found
}

func markCaseIdentifiers(found map[*ast.Ident]bool, clause *ast.CaseClause) {
	for _, expr := range clause.List {
		ast.Inspect(expr, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				found[id] = true
			}
			return true
		})
	}
}

func markComparedSelectors(found map[*ast.Ident]bool, n *ast.BinaryExpr) {
	if n.Op != token.EQL && n.Op != token.NEQ {
		return
	}
	for _, operand := range []ast.Expr{n.X, n.Y} {
		if sel, ok := ast.Unparen(operand).(*ast.SelectorExpr); ok {
			found[sel.Sel] = true
		}
	}
}

func (scan *destroyRuleScan) visit(owner types.Object, root ast.Node) {
	classification := classificationIdentifiers(root)
	ast.Inspect(root, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident:
			scan.visitIdentifier(owner, n, classification[n])
		case *ast.SelectorExpr:
			if sel := scan.source.info.Selections[n]; sel != nil {
				scan.visitInterfaceMethod(owner, sel)
			}
		case *ast.AssignStmt:
			scan.visitAssignment(owner, n)
		case *ast.CompositeLit:
			scan.visitLiteral(owner, n)
		}
		return true
	})
}

func (scan *destroyRuleScan) visitIdentifier(owner types.Object, n *ast.Ident, classification bool) {
	// Every mention counts, not only a call: a method value
	// handed to a wait would otherwise escape the rule.
	obj := scan.source.info.Uses[n]
	if fn, ok := obj.(*types.Func); ok {
		obj = fn.Origin()
	}
	if obj == nil || obj.Pkg() == nil {
		return
	}
	path := obj.Pkg().Path()
	switch {
	case obj.Pkg() == scan.source.pkg && (isFunc(obj) || obj.Parent() == scan.source.pkg.Scope()):
		scan.graph.add(obj, owner)
	case (path == clientPackage || strings.HasPrefix(path, clientPackage+"/")) && isFunc(obj) && destructiveClientCall.MatchString(obj.Name()):
		allowed := []string{"Delete"}
		if cancelClientCall.MatchString(obj.Name()) {
			allowed = append(allowed, "Invoke")
		}
		scan.sites = append(scan.sites, destroySite{"a delete or cancel", owner, n.Pos(), allowed})
	case path == "net/http" && obj.Name() == "MethodDelete" && !classification:
		scan.sites = append(scan.sites, destroySite{"a delete or cancel", owner, n.Pos(), []string{"Delete"}})
	case path == frameworkState && obj.Name() == "RemoveResource":
		scan.sites = append(scan.sites, destroySite{"a removal from state", owner, n.Pos(), []string{"Read"}})
	}
	if entryPoint(obj) == "Delete" {
		// Only another Delete may call one: the replacement
		// guard's hands the destroy to the resource it wraps.
		scan.sites = append(scan.sites, destroySite{"a call to a resource's Delete", owner, n.Pos(), []string{"Delete"}})
	}
}

func (scan *destroyRuleScan) visitAssignment(owner types.Object, n *ast.AssignStmt) {
	if n.Tok != token.ASSIGN {
		return
	}
	for _, lhs := range n.Lhs {
		if writesState(scan.source.info, lhs) {
			// A state upgrade and a moved block write the state
			// they translate. Neither can drop a live resource,
			// because the framework hands them one to carry over.
			scan.sites = append(scan.sites, destroySite{"an assignment of state", owner, lhs.Pos(), []string{"Read", "Create", "Delete", "UpgradeState", "MoveState"}})
		}
	}
}

func (scan *destroyRuleScan) visitLiteral(owner types.Object, n *ast.CompositeLit) {
	if !isClientStruct(scan.source.info.TypeOf(n)) {
		return
	}
	for _, elt := range n.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok && isEmptyListLiteral(scan.source.info, kv.Value) {
			scan.sites = append(scan.sites, destroySite{"a literal empty list", owner, kv.Pos(), []string{"Delete"}})
		}
	}
}

func isFunc(obj types.Object) bool {
	_, ok := obj.(*types.Func)
	return ok
}

// writesState says whether lhs is a whole tfsdk.State, or its Raw, so that
// assigning to it can drop the resource.
func writesState(info *types.Info, lhs ast.Expr) bool {
	if isNamed(info.TypeOf(lhs), frameworkState, "State") {
		return true
	}
	sel, ok := ast.Unparen(lhs).(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "Raw" && isNamed(info.TypeOf(sel.X), frameworkState, "State")
}

func isClientStruct(t types.Type) bool {
	if t == nil {
		return false
	}
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	named, ok := t.(*types.Named)
	if !ok || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != clientPackage {
		return false
	}
	_, ok = named.Underlying().(*types.Struct)
	return ok
}

// isEmptyListLiteral says whether e is a slice literal with nothing in it,
// or a pointer to one.
func isEmptyListLiteral(info *types.Info, e ast.Expr) bool {
	e = ast.Unparen(e)
	if u, ok := e.(*ast.UnaryExpr); ok && u.Op == token.AND {
		e = ast.Unparen(u.X)
	}
	lit, ok := e.(*ast.CompositeLit)
	if !ok || len(lit.Elts) > 0 {
		return false
	}
	_, ok = info.TypeOf(lit).Underlying().(*types.Slice)
	return ok
}

// describe names a function by its receiver type too, so two resources'
// Updates read apart.
func describe(obj types.Object) string {
	if fn, ok := obj.(*types.Func); ok {
		if recv := fn.Signature().Recv(); recv != nil {
			return types.TypeString(recv.Type(), types.RelativeTo(fn.Pkg())) + "." + fn.Name()
		}
	}
	return obj.Name()
}

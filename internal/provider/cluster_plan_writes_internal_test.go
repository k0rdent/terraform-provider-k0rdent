package provider

import (
	"context"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
)

// TestTheClusterPlanCannotReplaceOnAnUpgradeRoute covers what
// TestTheReplacementGuardCannotReachTheUpgradeClassifier leaves out: the
// cluster's ModifyPlan, which runs before the guard and calls the upgrade
// classifier. The guard reads ModifyPlan's RequiresReplace and the replacing
// attributes' final planned values, so ModifyPlan writing either after or from
// a classifier call would let routing an upgrade add or drop a replacement.
//
// It does write them: the SSH key checks write `ssh_access` and add it to
// RequiresReplace, and the adopt-only, unread-attribute and resume plans
// rewrite the whole plan. So, reading the type-checked source, this test finds
// every function ModifyPlan reaches that writes a replacing attribute, the
// whole plan, the whole response, or RequiresReplace, and fails if any of them
// reaches classifyRefChange, or if ModifyPlan runs any of them in or after its
// first statement that reaches classifyRefChange. A deferred call counts as
// the last. An attribute replaces when its schema carries a RequiresReplace
// modifier or when ModifyPlan adds it to RequiresReplace, as the scope does
// `region` and `project` and a failed create `state`.
//
// A function literal held in a package-level variable counts as a function.
//
// It fails too on what it can't follow: a plan write whose path doesn't
// resolve to attribute names, a plan write method taken as a value, a plan
// converted to an interface or passed to another package, an addition to
// RequiresReplace that doesn't resolve, and any use of RequiresReplace but an
// assignment, len or range (its address, an alias or an index could write it
// unseen). And on memory a later plan could read before its own classifier
// call: anything run at or after the first classifier statement, ModifyPlan's
// own statements included, or reached from the classifier, that writes a
// package-level variable or private state, or hands on a package-level
// variable a write could go through.
func TestTheClusterPlanCannotReplaceOnAnUpgradeRoute(t *testing.T) {
	var resp resource.SchemaResponse
	(&clusterResource{}).Schema(context.Background(), resource.SchemaRequest{}, &resp)
	replacing := map[string]string{} // each replacing attribute, and why it replaces
	for name, a := range resp.Schema.Attributes {
		if len(replacementModifiers(a)) > 0 {
			replacing[name] = "it has a replacement modifier"
		}
		if nested, ok := a.(schema.SingleNestedAttribute); ok {
			for _, b := range nested.Attributes {
				if _, ok := replacing[name]; !ok && len(replacementModifiers(b)) > 0 {
					replacing[name] = "it holds one with a replacement modifier" // a write to the object writes it too
				}
			}
		}
	}
	if len(replacing) == 0 {
		t.Fatal("the cluster's schema has no replacing attribute, so this test is reading the wrong schema")
	}
	for _, problem := range clusterPlanReplacementWrites(t, checkedProvider(t), replacing) {
		t.Error(problem)
	}
}

func TestClusterPlanWriteGuardRejectsReassignedAttribute(t *testing.T) {
	for name, reassignment := range map[string]string{
		"plain assignment":        `name = "id"`,
		"mixed short declaration": `name, other := "id", 1; _ = other`,
		"compound assignment":     `name += "-suffix"`,
		"existing range binding":  `for _, name = range []string{"id"} {}`,
		"parenthesized target":    `(name) = "id"`,
		"address alias":           `alias := &name; *alias = "id"`,
	} {
		t.Run(name, func(t *testing.T) {
			checkReassignedAttribute(t, reassignment)
		})
	}
}

func checkReassignedAttribute(t *testing.T, reassignment string) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", `package fixture
func use(string) {}
func f() {
	name := "node_count"
	`+reassignment+`
	use(name)
}`, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := destroyRuleTypeInfo()
	pkg, err := new(types.Config).Check("fixture", fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatal(err)
	}
	c := checkedPackage{fset: fset, files: []*ast.File{file}, info: info, pkg: pkg}
	var call *ast.CallExpr
	ast.Inspect(file, func(n ast.Node) bool {
		if candidate, ok := n.(*ast.CallExpr); ok {
			call = candidate
		}
		return true
	})
	if call == nil {
		t.Fatal("the fixture has no attribute use")
	}
	if names, ok := attributeNames(info, localDefinitions(c), call.Args[0]); ok {
		t.Fatalf("a reassigned attribute resolved to its initial value %v", names)
	}
}

// clusterPlanReplacementWrites answers every way the cluster's ModifyPlan can
// write a replacement after or from the upgrade classifier, sorted.
func clusterPlanReplacementWrites(t *testing.T, c checkedPackage, replacing map[string]string) []string {
	t.Helper()
	mentions := mentionGraph(c)
	modifyPlan, _, _ := types.LookupFieldOrMethod(types.NewPointer(mustLookup(t, c, "clusterResource").Type()), true, c.pkg, "ModifyPlan")
	if modifyPlan == nil {
		t.Fatal("found no (*clusterResource).ModifyPlan, so this test is reading the wrong source")
	}
	classifier := mustLookup(t, c, "classifyRefChange")
	reached := forwardFrom(mentions, modifyPlan)
	if !hasKey(reached, classifier) {
		t.Fatal("the cluster's ModifyPlan doesn't reach classifyRefChange, so this test is reading the wrong graph")
	}

	defs := localDefinitions(c)
	bodies, modifyPlanBody := packageBodies(c, modifyPlan)
	// An attribute ModifyPlan adds to RequiresReplace replaces as surely as one
	// with a replacement modifier, so it's found first, from every addition.
	problems := addedReplacements(c, defs, bodies, reached, replacing)
	writers, found := replacingWriters(c, defs, bodies, reached, replacing)
	problems = append(problems, found...)
	if len(writers) == 0 {
		t.Fatal("found no replacing write under the cluster's ModifyPlan, so this test is reading the wrong source")
	}

	for w, at := range writers {
		if via := forwardFrom(mentions, w); hasKey(via, classifier) {
			problems = append(problems, at+" is written by "+describe(w)+", which reaches the upgrade classifier: "+pathTo(via, classifier))
		}
	}
	after := classifierRun{c: c, mentions: mentions, classifier: classifier, owner: describe(modifyPlan), writers: writers}
	problems = append(problems, after.check(runOrder(modifyPlanBody))...)
	problems = append(problems, rememberedWrites(c, mentions, bodies, after.reached)...)
	sort.Strings(problems)
	return slices.Compact(problems)
}

// mentionGraph answers what each of the package's functions and variables
// mentions: the reachability scan's graph turned around.
func mentionGraph(c checkedPackage) map[types.Object][]types.Object {
	mentions := map[types.Object][]types.Object{}
	for obj, owners := range scanPackage(c).graph {
		for owner := range owners {
			mentions[owner] = append(mentions[owner], obj)
		}
	}
	return mentions
}

// mustLookup answers the package-level object called name, or stops the test.
func mustLookup(t *testing.T, c checkedPackage, name string) types.Object {
	t.Helper()
	obj := c.pkg.Scope().Lookup(name)
	if obj == nil {
		t.Fatalf("found no %s, so this test is reading the wrong source", name)
	}
	return obj
}

// packageBodies answers each function's body, and each package-level
// variable's value, since a function literal stored in one runs wherever the
// variable is mentioned, and the body of fn on its own.
func packageBodies(c checkedPackage, fn types.Object) (map[types.Object]ast.Node, *ast.BlockStmt) {
	bodies := map[types.Object]ast.Node{}
	var fnBody *ast.BlockStmt
	for _, file := range c.files {
		for _, decl := range file.Decls {
			if body := addDeclarationBodies(c, bodies, decl, fn); body != nil {
				fnBody = body
			}
		}
	}
	return bodies, fnBody
}

// addDeclarationBodies adds decl's function body or variable values to bodies,
// and answers the body when decl declares fn.
func addDeclarationBodies(c checkedPackage, bodies map[types.Object]ast.Node, decl ast.Decl, fn types.Object) *ast.BlockStmt {
	switch decl := decl.(type) {
	case *ast.FuncDecl:
		if decl.Body != nil {
			bodies[c.info.Defs[decl.Name]] = decl.Body
		}
		if c.info.Defs[decl.Name] == fn {
			return decl.Body
		}
	case *ast.GenDecl:
		for _, spec := range decl.Specs {
			addValueBodies(c, bodies, spec)
		}
	}
	return nil
}

// addValueBodies adds each value a var or const spec declares to bodies.
func addValueBodies(c checkedPackage, bodies map[types.Object]ast.Node, spec ast.Spec) {
	vs, ok := spec.(*ast.ValueSpec)
	if !ok {
		return
	}
	for i, value := range vs.Values {
		bodies[c.info.Defs[vs.Names[min(i, len(vs.Names)-1)]]] = value
	}
}

// addedReplacements adds to replacing each attribute a body reached adds to
// RequiresReplace, with where, and answers each RequiresReplace use it can't
// follow.
func addedReplacements(c checkedPackage, defs map[types.Object]ast.Node, bodies map[types.Object]ast.Node,
	reached map[types.Object]types.Object, replacing map[string]string,
) []string {
	var problems []string
	for owner, body := range bodies {
		if !hasKey(reached, owner) {
			continue
		}
		added, unfollowed := requiresReplaceUses(c, defs, body)
		problems = append(problems, unfollowed...)
		for name, at := range added {
			if !hasKey(replacing, name) {
				replacing[name] = "ModifyPlan adds it to RequiresReplace at " + at
			}
		}
	}
	return problems
}

// replacingWriters answers each reached function that writes a replacing
// attribute, the whole plan, the whole response or RequiresReplace, with where
// its first write is, and each plan write or hand-off it can't follow.
func replacingWriters(c checkedPackage, defs map[types.Object]ast.Node, bodies map[types.Object]ast.Node,
	reached map[types.Object]types.Object, replacing map[string]string,
) (map[types.Object]string, []string) {
	writers := map[types.Object]string{}
	var problems []string
	for owner, body := range bodies {
		if !hasKey(reached, owner) {
			continue
		}
		var results *types.Tuple
		if fn, ok := owner.(*types.Func); ok {
			results = fn.Signature().Results()
		}
		problems = append(problems, planHandedOn(c, body, results)...)
		s := planWriteScan{c: c, defs: defs, replacing: replacing, called: map[ast.Expr]bool{}}
		ast.Inspect(body, s.visit)
		problems = append(problems, s.problems...)
		if s.first != "" {
			writers[owner] = s.first
		}
	}
	return writers, problems
}

// planWriteScan finds, in one body, where the first replacing write is and
// each plan write it can't follow.
type planWriteScan struct {
	c         checkedPackage
	defs      map[types.Object]ast.Node
	replacing map[string]string
	called    map[ast.Expr]bool // each function expression a call calls
	first     string            // where the first write is, and what it writes
	problems  []string
}

func (s *planWriteScan) note(at token.Pos, what string) {
	if s.first == "" {
		s.first = s.c.fset.Position(at).String() + ": " + what
	}
}

func (s *planWriteScan) visit(n ast.Node) bool {
	switch n := n.(type) {
	case *ast.AssignStmt:
		for _, lhs := range n.Lhs {
			s.assigned(lhs)
		}
	case *ast.SelectorExpr:
		if writesThroughPlanMethod(s.c.info, n) && !s.called[n] {
			s.problems = append(s.problems, s.c.fset.Position(n.Pos()).String()+": a plan write this test can't follow: a method value or expression")
		}
	case *ast.CallExpr:
		s.call(n)
	}
	return true
}

func (s *planWriteScan) assigned(lhs ast.Expr) {
	if writesPlan(s.c.info, lhs) {
		s.note(lhs.Pos(), "the whole plan")
	}
	if isRequiresReplace(s.c.info, lhs) {
		s.note(lhs.Pos(), "RequiresReplace")
	}
	if t := s.c.info.TypeOf(lhs); !isPointer(t) && isNamed(t, frameworkResource, "ModifyPlanResponse") {
		s.note(lhs.Pos(), "the whole response")
	}
}

func (s *planWriteScan) call(n *ast.CallExpr) {
	s.called[ast.Unparen(n.Fun)] = true
	switch planMethod(s.c.info, n) {
	case "Set":
		s.note(n.Pos(), "the whole plan")
	case "SetAttribute":
		names, ok := pathRoots(s.c.info, s.defs, n.Args[1])
		if !ok {
			s.problems = append(s.problems, s.c.fset.Position(n.Pos()).String()+": a plan write this test can't resolve to attribute names")
		}
		for _, name := range names {
			if why, ok := s.replacing[name]; ok {
				s.note(n.Pos(), "`"+name+"` ("+why+")")
			}
		}
	}
}

// runOrder answers body's statements in the order they run, deferred calls
// last.
func runOrder(body *ast.BlockStmt) []ast.Stmt {
	var order, deferred []ast.Stmt
	for _, stmt := range body.List {
		if _, ok := stmt.(*ast.DeferStmt); ok {
			deferred = append(deferred, stmt)
			continue
		}
		order = append(order, stmt)
	}
	slices.Reverse(deferred)
	return append(order, deferred...)
}

// classifierRun checks ModifyPlan's statements from its first that reaches
// the classifier on, and collects what they mention.
type classifierRun struct {
	c          checkedPackage
	mentions   map[types.Object][]types.Object
	classifier types.Object
	owner      string // ModifyPlan, as messages name it
	writers    map[types.Object]string
	reached    []types.Object // the classifier, and what the statements at or after it mention
}

// check answers each write to memory in, and each writer run by, a statement
// of order at or after the first that reaches the classifier.
func (r *classifierRun) check(order []ast.Stmt) []string {
	r.reached = []types.Object{r.classifier}
	start := slices.IndexFunc(order, r.reachesClassifier)
	if start < 0 {
		return nil
	}
	classifiedAt := r.c.fset.Position(order[start].Pos()).String()
	var problems []string
	for _, stmt := range order[start:] {
		called := statementMentions(r.c, stmt)
		problems = append(problems, memoryWrites(r.c, r.owner, stmt)...)
		r.reached = append(r.reached, called...)
		for _, obj := range called {
			problems = append(problems, r.writersRun(obj, stmt, classifiedAt)...)
		}
	}
	return problems
}

func (r *classifierRun) reachesClassifier(stmt ast.Stmt) bool {
	return slices.ContainsFunc(statementMentions(r.c, stmt), func(obj types.Object) bool {
		return hasKey(forwardFrom(r.mentions, obj), r.classifier)
	})
}

// writersRun answers each writer obj reaches, which stmt runs at or after the
// first call that reaches the classifier.
func (r *classifierRun) writersRun(obj types.Object, stmt ast.Stmt, classifiedAt string) []string {
	var problems []string
	via := forwardFrom(r.mentions, obj)
	for w, at := range r.writers {
		if hasKey(via, w) {
			problems = append(problems, at+" is written by "+describe(w)+", which ModifyPlan runs at or after its first "+
				"call that reaches the upgrade classifier ("+classifiedAt+"), at "+r.c.fset.Position(stmt.Pos()).String()+": "+pathTo(via, w))
		}
	}
	return problems
}

// rememberedWrites answers each write to memory in what roots reach. What runs
// at or after the classifier can't leave anything for a later plan to read: a
// writer that runs before it there would plan from it.
func rememberedWrites(c checkedPackage, mentions map[types.Object][]types.Object, bodies map[types.Object]ast.Node, roots []types.Object) []string {
	var problems []string
	remembered := map[types.Object]bool{}
	for _, root := range roots {
		for obj := range forwardFrom(mentions, root) {
			if body, ok := bodies[obj]; ok && !remembered[obj] {
				remembered[obj] = true
				problems = append(problems, memoryWrites(c, describe(obj), body)...)
			}
		}
	}
	return problems
}

// forwardFrom answers every function and variable the roots reach, each with
// the one that first reached it.
func forwardFrom(mentions map[types.Object][]types.Object, roots ...types.Object) map[types.Object]types.Object {
	via := map[types.Object]types.Object{}
	queue := []types.Object{}
	for _, r := range roots {
		via[r] = nil
		queue = append(queue, r)
	}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		for _, m := range mentions[n] {
			if _, seen := via[m]; !seen {
				via[m] = n
				queue = append(queue, m)
			}
		}
	}
	return via
}

func hasKey[K comparable, V any](m map[K]V, k K) bool {
	_, ok := m[k]
	return ok
}

// pathTo names the calls from forwardFrom's root to obj.
func pathTo(via map[types.Object]types.Object, obj types.Object) string {
	var out []string
	for n := obj; n != nil; n = via[n] {
		out = append(out, describe(n))
	}
	slices.Reverse(out)
	return strings.Join(out, " calls ")
}

// statementMentions answers the package's functions and variables stmt names.
func statementMentions(c checkedPackage, stmt ast.Stmt) []types.Object {
	var out []types.Object
	ast.Inspect(stmt, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		obj := c.info.Uses[id]
		if fn, ok := obj.(*types.Func); ok {
			obj = fn.Origin()
		}
		if obj != nil && obj.Pkg() == c.pkg && (isFunc(obj) || obj.Parent() == c.pkg.Scope()) && !slices.Contains(out, obj) {
			out = append(out, obj)
		}
		return true
	})
	return out
}

// planMethod names the tfsdk.Plan method call is, or answers "".
func planMethod(info *types.Info, call *ast.CallExpr) string {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || !isNamed(info.TypeOf(sel.X), frameworkState, "Plan") {
		return ""
	}
	return sel.Sel.Name
}

// writesThroughPlanMethod says whether sel names a tfsdk.Plan method that can
// change the plan, which is any but its reads.
func writesThroughPlanMethod(info *types.Info, sel *ast.SelectorExpr) bool {
	fn, ok := info.Uses[sel.Sel].(*types.Func)
	if !ok {
		return false
	}
	recv := fn.Signature().Recv()
	if recv == nil || !isNamed(recv.Type(), frameworkState, "Plan") {
		return false
	}
	switch fn.Name() {
	case "Get", "GetAttribute", "PathMatches":
		return false
	}
	return true
}

// planHandedOn answers each place body hands a plan where this test can't
// follow its writes: converted to an interface, whose methods could set it,
// or passed to another package's function.
func planHandedOn(c checkedPackage, body ast.Node, results *types.Tuple) []string {
	s := planHandOnScan{c: c, stack: []*types.Tuple{results}}
	ast.Inspect(body, s.visit)
	return s.out
}

// planHandOnScan finds where one body hands a plan on.
type planHandOnScan struct {
	c     checkedPackage
	stack []*types.Tuple // the enclosing functions' results, innermost last
	out   []string
}

func (s *planHandOnScan) isPlan(e ast.Expr) bool {
	return isNamed(s.c.info.TypeOf(e), frameworkState, "Plan")
}

func (s *planHandOnScan) check(e ast.Expr, to types.Type, why string) {
	if to != nil && types.IsInterface(to) && s.isPlan(e) {
		s.out = append(s.out, s.c.fset.Position(e.Pos()).String()+": a plan this test can't follow: "+why)
	}
}

func (s *planHandOnScan) visit(n ast.Node) bool {
	switch n := n.(type) {
	case *ast.FuncLit:
		s.funcLit(n)
		return false
	case *ast.ReturnStmt:
		s.returned(n)
	case *ast.CallExpr:
		s.call(n)
	case *ast.AssignStmt:
		s.assigned(n)
	case *ast.ValueSpec:
		s.declared(n)
	case *ast.CompositeLit:
		s.stored(n)
	case *ast.SendStmt:
		if ch, ok := s.c.info.TypeOf(n.Chan).Underlying().(*types.Chan); ok {
			s.check(n.Value, ch.Elem(), "sent as an interface")
		}
	}
	return true
}

func (s *planHandOnScan) funcLit(n *ast.FuncLit) {
	var results *types.Tuple
	if sig, ok := s.c.info.TypeOf(n).(*types.Signature); ok {
		results = sig.Results()
	}
	s.stack = append(s.stack, results)
	ast.Inspect(n.Body, s.visit)
	s.stack = s.stack[:len(s.stack)-1]
}

func (s *planHandOnScan) returned(n *ast.ReturnStmt) {
	r := s.stack[len(s.stack)-1]
	if r == nil || r.Len() != len(n.Results) {
		return
	}
	for i, e := range n.Results {
		s.check(e, r.At(i).Type(), "returned as an interface")
	}
}

func (s *planHandOnScan) call(n *ast.CallExpr) {
	if tv := s.c.info.Types[n.Fun]; tv.IsType() {
		for _, e := range n.Args {
			s.check(e, tv.Type, "converted to an interface")
		}
		return
	}
	sig, ok := s.c.info.TypeOf(n.Fun).Underlying().(*types.Signature)
	if !ok {
		return
	}
	fn := calledFunc(s.c.info, n.Fun)
	for i, e := range n.Args {
		s.argument(n, sig, fn, i, e)
	}
}

// argument checks the call's ith argument e, passed to fn of signature sig.
func (s *planHandOnScan) argument(n *ast.CallExpr, sig *types.Signature, fn *types.Func, i int, e ast.Expr) {
	if fn != nil && fn.Pkg() != s.c.pkg && s.isPlan(e) {
		s.out = append(s.out, s.c.fset.Position(e.Pos()).String()+": a plan this test can't follow: passed to "+fn.FullName())
	}
	params := sig.Params()
	if params.Len() == 0 {
		return
	}
	at := params.At(min(i, params.Len()-1)).Type()
	if sig.Variadic() && i >= params.Len()-1 && !n.Ellipsis.IsValid() {
		if sl, ok := at.(*types.Slice); ok {
			at = sl.Elem()
		}
	}
	s.check(e, at, "passed as an interface")
}

func (s *planHandOnScan) assigned(n *ast.AssignStmt) {
	if n.Tok != token.ASSIGN || len(n.Lhs) != len(n.Rhs) {
		return
	}
	for i, lhs := range n.Lhs {
		s.check(n.Rhs[i], s.c.info.TypeOf(lhs), "assigned to an interface")
	}
}

func (s *planHandOnScan) declared(n *ast.ValueSpec) {
	if n.Type == nil {
		return
	}
	for _, e := range n.Values {
		s.check(e, s.c.info.TypeOf(n.Type), "assigned to an interface")
	}
}

func (s *planHandOnScan) stored(n *ast.CompositeLit) {
	for _, elt := range n.Elts {
		e := elt
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			e = kv.Value
		}
		s.check(e, compositeElement(s.c.info, n, elt), "stored as an interface")
	}
}

// calledFunc answers the function or method fun names, or nil for a function
// value.
func calledFunc(info *types.Info, fun ast.Expr) *types.Func {
	switch f := ast.Unparen(fun).(type) {
	case *ast.Ident:
		if fn, ok := info.Uses[f].(*types.Func); ok {
			return fn
		}
	case *ast.SelectorExpr:
		if fn, ok := info.Uses[f.Sel].(*types.Func); ok {
			return fn
		}
	case *ast.IndexExpr:
		return calledFunc(info, f.X)
	case *ast.IndexListExpr:
		return calledFunc(info, f.X)
	}
	return nil
}

// compositeElement answers the type a composite literal's element takes: a
// struct field's, or a slice's, array's or map's element.
func compositeElement(info *types.Info, lit *ast.CompositeLit, elt ast.Expr) types.Type {
	switch t := info.TypeOf(lit).Underlying().(type) {
	case *types.Struct:
		return structElement(t, lit, elt)
	case *types.Slice:
		return t.Elem()
	case *types.Array:
		return t.Elem()
	case *types.Map:
		return t.Elem()
	}
	return nil
}

// structElement answers the type of the struct field a literal's element
// sets, keyed or positional.
func structElement(t *types.Struct, lit *ast.CompositeLit, elt ast.Expr) types.Type {
	if kv, ok := elt.(*ast.KeyValueExpr); ok {
		return fieldNamed(t, kv.Key)
	}
	for i, e := range lit.Elts {
		if e == elt && i < t.NumFields() {
			return t.Field(i).Type()
		}
	}
	return nil
}

// fieldNamed answers the type of t's field key names, or nil.
func fieldNamed(t *types.Struct, key ast.Expr) types.Type {
	k, ok := key.(*ast.Ident)
	if !ok {
		return nil
	}
	for i := range t.NumFields() {
		if t.Field(i).Name() == k.Name {
			return t.Field(i).Type()
		}
	}
	return nil
}

// writesPlan says whether lhs is a whole tfsdk.Plan or its Raw.
func writesPlan(info *types.Info, lhs ast.Expr) bool {
	if isNamed(info.TypeOf(lhs), frameworkState, "Plan") {
		return true
	}
	sel, ok := ast.Unparen(lhs).(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "Raw" && isNamed(info.TypeOf(sel.X), frameworkState, "Plan")
}

// localDefinitions maps each variable to the expression it was defined from: a
// `:=` or `var` right-hand side, or the range statement that binds it.
// A later plain assignment clears the definition so path resolution fails closed.
func localDefinitions(c checkedPackage) map[types.Object]ast.Node {
	defs := map[types.Object]ast.Node{}
	for _, file := range c.files {
		ast.Inspect(file, func(n ast.Node) bool {
			recordDefinition(c.info, defs, n)
			return true
		})
	}
	return defs
}

// recordDefinition adds to defs each variable n defines.
func recordDefinition(info *types.Info, defs map[types.Object]ast.Node, n ast.Node) {
	switch n := n.(type) {
	case *ast.AssignStmt:
		defineFromAssignment(info, defs, n)
	case *ast.ValueSpec:
		defineFromValues(info, defs, n)
	case *ast.RangeStmt:
		defineFromRange(info, defs, n)
	case *ast.UnaryExpr:
		if n.Op == token.AND {
			forgetDefinition(info, defs, n.X)
		}
	}
}

func forgetDefinition(info *types.Info, defs map[types.Object]ast.Node, target ast.Expr) {
	if id, ok := ast.Unparen(target).(*ast.Ident); ok {
		if _, known := defs[info.Uses[id]]; known {
			defs[info.Uses[id]] = nil
		}
	}
}

func defineFromAssignment(info *types.Info, defs map[types.Object]ast.Node, n *ast.AssignStmt) {
	for _, lhs := range n.Lhs {
		forgetDefinition(info, defs, lhs)
	}
	if n.Tok != token.DEFINE || len(n.Lhs) != len(n.Rhs) {
		return
	}
	for i, lhs := range n.Lhs {
		if id, ok := lhs.(*ast.Ident); ok && info.Defs[id] != nil {
			defs[info.Defs[id]] = n.Rhs[i]
		}
	}
}

func defineFromValues(info *types.Info, defs map[types.Object]ast.Node, n *ast.ValueSpec) {
	for i, id := range n.Names {
		if i < len(n.Values) && info.Defs[id] != nil {
			defs[info.Defs[id]] = n.Values[i]
		}
	}
}

func defineFromRange(info *types.Info, defs map[types.Object]ast.Node, n *ast.RangeStmt) {
	for _, e := range []ast.Expr{n.Key, n.Value} {
		id, ok := e.(*ast.Ident)
		if !ok {
			continue
		}
		if info.Defs[id] != nil {
			defs[info.Defs[id]] = n
		} else if _, known := defs[info.Uses[id]]; known {
			defs[info.Uses[id]] = nil
		}
	}
}

// pathRoots resolves a path expression to the top-level attribute names it can
// name: path.Root of a name this file spells, followed by any steps into it.
func pathRoots(info *types.Info, defs map[types.Object]ast.Node, e ast.Expr) ([]string, bool) {
	e = ast.Unparen(e)
	if id, ok := e.(*ast.Ident); ok {
		def, ok := defs[info.Uses[id]].(ast.Expr)
		if !ok {
			return nil, false
		}
		return pathRoots(info, defs, def)
	}
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return nil, false
	}
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return nil, false
	}
	if fn, ok := info.Uses[sel.Sel].(*types.Func); ok && fn.Pkg() != nil &&
		fn.Pkg().Path() == "github.com/hashicorp/terraform-plugin-framework/path" && fn.Name() == "Root" {
		return attributeNames(info, defs, call.Args[0])
	}
	// A step into a path, such as AtName: the root is the receiver's.
	return pathRoots(info, defs, sel.X)
}

// attributeNames resolves a string expression to every value it can take: a
// constant, or a variable ranging over a literal's keys, or a field of a
// literal's elements.
func attributeNames(info *types.Info, defs map[types.Object]ast.Node, e ast.Expr) ([]string, bool) {
	e = ast.Unparen(e)
	if tv := info.Types[e]; tv.Value != nil && tv.Value.Kind() == constant.String {
		return []string{constant.StringVal(tv.Value)}, true
	}
	field := ""
	if sel, ok := e.(*ast.SelectorExpr); ok {
		field, e = sel.Sel.Name, sel.X
	}
	id, ok := e.(*ast.Ident)
	if !ok {
		return nil, false
	}
	obj := info.Uses[id]
	switch def := defs[obj].(type) {
	case *ast.RangeStmt:
		return rangedNames(info, defs, def, obj, field)
	case ast.Expr:
		if field == "" {
			return attributeNames(info, defs, def)
		}
	}
	return nil, false
}

// rangedNames resolves obj, a variable def ranges over a literal with, or
// field of it when field is set, to every value it can take.
func rangedNames(info *types.Info, defs map[types.Object]ast.Node, def *ast.RangeStmt, obj types.Object, field string) ([]string, bool) {
	lit, ok := ast.Unparen(def.X).(*ast.CompositeLit)
	if !ok {
		return nil, false
	}
	key, isIdent := def.Key.(*ast.Ident)
	isKey := isIdent && info.Defs[key] == obj
	var out []string
	for _, elt := range lit.Elts {
		names, ok := attributeNames(info, defs, rangedElement(info, elt, isKey, field))
		if !ok {
			return nil, false
		}
		out = append(out, names...)
	}
	return out, true
}

// rangedElement answers what a range variable takes from one of the literal's
// elements: its key or its value, or field of that when field is set.
func rangedElement(info *types.Info, elt ast.Expr, isKey bool, field string) ast.Expr {
	v := elt
	if kv, ok := elt.(*ast.KeyValueExpr); ok {
		v = kv.Value
		if isKey {
			v = kv.Key
		}
	}
	if field != "" {
		v = literalField(info, v, field)
	}
	return v
}

// literalField finds the named field of a struct literal, positional or keyed.
func literalField(info *types.Info, e ast.Expr, field string) ast.Expr {
	lit, ok := ast.Unparen(e).(*ast.CompositeLit)
	if !ok {
		return e
	}
	st, ok := info.TypeOf(lit).Underlying().(*types.Struct)
	if !ok {
		return e
	}
	for i, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if k, ok := kv.Key.(*ast.Ident); ok && k.Name == field {
				return kv.Value
			}
			continue
		}
		if i < st.NumFields() && st.Field(i).Name() == field {
			return elt
		}
	}
	return e
}

// isRequiresReplace says whether e is a ModifyPlan response's RequiresReplace.
func isRequiresReplace(info *types.Info, e ast.Expr) bool {
	sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "RequiresReplace" && isNamed(info.TypeOf(sel.X), frameworkResource, "ModifyPlanResponse")
}

func isPointer(t types.Type) bool {
	_, ok := t.(*types.Pointer)
	return ok
}

// isCallTo says whether fun names the builtin, or the function of package
// pkg, called name.
func isCallTo(info *types.Info, fun ast.Expr, pkg, name string) bool {
	var id *ast.Ident
	switch f := ast.Unparen(fun).(type) {
	case *ast.Ident:
		id = f
	case *ast.SelectorExpr:
		id = f.Sel
	case *ast.IndexExpr: // an explicit instantiation
		return isCallTo(info, f.X, pkg, name)
	default:
		return false
	}
	switch obj := info.Uses[id].(type) {
	case *types.Builtin:
		return pkg == "" && obj.Name() == name
	case *types.Func:
		return obj.Pkg() != nil && obj.Pkg().Path() == pkg && obj.Name() == name
	}
	return false
}

// requiresReplaceUses answers the attribute names body adds to a ModifyPlan
// response's RequiresReplace, each with where, and every use of that list it
// can't follow. It follows an assignment of nil, of an append of paths to the
// list itself, or of slices.DeleteFunc over it, and reading it with len or
// range. Any other use, such as its address, an alias of it or an index into
// it, could write it unseen.
func requiresReplaceUses(c checkedPackage, defs map[types.Object]ast.Node, body ast.Node) (map[string]string, []string) {
	s := requiresReplaceScan{c: c, defs: defs, added: map[string]string{}, followed: map[ast.Expr]bool{}}
	ast.Inspect(body, s.visit)
	return s.added, s.problems
}

// requiresReplaceScan follows one body's uses of RequiresReplace.
type requiresReplaceScan struct {
	c        checkedPackage
	defs     map[types.Object]ast.Node
	added    map[string]string // each attribute name added, and where
	followed map[ast.Expr]bool // each use of the list followed so far
	problems []string
}

func (s *requiresReplaceScan) unfollowed(at token.Pos, why string) {
	s.problems = append(s.problems, s.c.fset.Position(at).String()+": a RequiresReplace use this test can't follow: "+why)
}

func (s *requiresReplaceScan) visit(n ast.Node) bool {
	switch n := n.(type) {
	case *ast.AssignStmt:
		for i, lhs := range n.Lhs {
			if isRequiresReplace(s.c.info, lhs) {
				s.assigned(n, i, lhs)
			}
		}
	case *ast.CallExpr:
		if isCallTo(s.c.info, n.Fun, "", "len") && len(n.Args) == 1 && isRequiresReplace(s.c.info, n.Args[0]) {
			s.followed[ast.Unparen(n.Args[0])] = true
		}
	case *ast.RangeStmt:
		if isRequiresReplace(s.c.info, n.X) {
			s.followed[ast.Unparen(n.X)] = true
		}
	case *ast.SelectorExpr:
		if isRequiresReplace(s.c.info, n) && !s.followed[n] {
			s.unfollowed(n.Pos(), "a use other than an assignment, len or range, which could write it through an alias")
		}
	}
	return true
}

// assigned follows the assignment n makes to lhs, its ith left-hand side and
// a RequiresReplace.
func (s *requiresReplaceScan) assigned(n *ast.AssignStmt, i int, lhs ast.Expr) {
	s.followed[ast.Unparen(lhs)] = true
	if len(n.Rhs) != len(n.Lhs) || n.Tok != token.ASSIGN {
		s.unfollowed(lhs.Pos(), "not a plain assignment")
		return
	}
	rhs := ast.Unparen(n.Rhs[i])
	if s.c.info.Types[rhs].IsNil() {
		return
	}
	call, ok := rhs.(*ast.CallExpr)
	if !ok || len(call.Args) == 0 || !isRequiresReplace(s.c.info, call.Args[0]) {
		s.unfollowed(rhs.Pos(), "an assignment of something other than the list itself, changed")
		return
	}
	s.followed[ast.Unparen(call.Args[0])] = true
	switch {
	case isCallTo(s.c.info, call.Fun, "", "append") && !call.Ellipsis.IsValid():
		s.appended(call.Args[1:])
	case isCallTo(s.c.info, call.Fun, "slices", "DeleteFunc"):
		// It only removes.
	default:
		s.unfollowed(call.Pos(), "a change other than an append of paths or slices.DeleteFunc")
	}
}

// appended records the attribute names each path appended to the list names.
func (s *requiresReplaceScan) appended(paths []ast.Expr) {
	for _, arg := range paths {
		names, ok := pathRoots(s.c.info, s.defs, arg)
		if !ok {
			s.unfollowed(arg.Pos(), "an added path this test can't resolve to attribute names")
		}
		for _, name := range names {
			if _, seen := s.added[name]; !seen {
				s.added[name] = s.c.fset.Position(arg.Pos()).String()
			}
		}
	}
}

// rootObject answers the variable an expression such as a.b[i].c or *p starts
// from, or nil when it starts from a call or a literal.
func rootObject(info *types.Info, e ast.Expr) types.Object {
	for {
		switch x := ast.Unparen(e).(type) {
		case *ast.Ident:
			if obj := info.Uses[x]; obj != nil {
				return obj
			}
			return info.Defs[x]
		case *ast.SelectorExpr:
			if id, ok := ast.Unparen(x.X).(*ast.Ident); ok {
				if _, isPkg := info.Uses[id].(*types.PkgName); isPkg {
					return info.Uses[x.Sel] // another package's variable
				}
			}
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		case *ast.SliceExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		default:
			return nil
		}
	}
}

func isPackageVariable(obj types.Object) bool {
	v, ok := obj.(*types.Var)
	return ok && !v.IsField() && v.Pkg() != nil && v.Parent() == v.Pkg().Scope()
}

// memoryWrites answers every write in body that outlives the plan: to a
// package-level variable (assigned, stepped, sent to, cleared, deleted from,
// taken the address of, or the receiver of a pointer method), or to private
// state (a response's Private, or any SetKey call).
func memoryWrites(c checkedPackage, owner string, body ast.Node) []string {
	s := memoryScan{c: c, owner: owner}
	ast.Inspect(body, s.visit)
	return s.out
}

// memoryScan finds the writes in one body that outlive the plan.
type memoryScan struct {
	c     checkedPackage
	owner string // the function the body is, as messages name it
	out   []string
}

func (s *memoryScan) found(at token.Pos, what string) {
	s.out = append(s.out, s.c.fset.Position(at).String()+": "+s.owner+", which runs at or after the upgrade classifier, "+what)
}

func (s *memoryScan) global(e ast.Expr) bool { return isPackageVariable(rootObject(s.c.info, e)) }

// handOn finds this package's variable, or part of one, that a write can go
// through, handed to other code: passed, assigned, stored, returned or sent.
// An error is left out: a package's errors are sentinels that are compared and
// printed.
func (s *memoryScan) handOn(e ast.Expr) {
	obj := rootObject(s.c.info, e)
	if isPackageVariable(obj) && obj.Pkg() == s.c.pkg && sharesMemory(s.c.pkg, s.c.info.TypeOf(e)) &&
		!types.Identical(s.c.info.TypeOf(e), types.Universe.Lookup("error").Type()) {
		s.found(e.Pos(), "hands on a package-level variable that could be written through")
	}
}

func (s *memoryScan) handOnAll(es []ast.Expr) {
	for _, e := range es {
		s.handOn(e)
	}
}

func (s *memoryScan) visit(n ast.Node) bool {
	switch n := n.(type) {
	case *ast.AssignStmt:
		s.assigned(n)
	case *ast.ValueSpec:
		s.handOnAll(n.Values)
	case *ast.ReturnStmt:
		s.handOnAll(n.Results)
	case *ast.CompositeLit:
		s.stored(n)
	case *ast.RangeStmt:
		s.ranged(n)
	case *ast.IncDecStmt:
		if s.global(n.X) {
			s.found(n.Pos(), "writes a package-level variable")
		}
	case *ast.SendStmt:
		if s.global(n.Chan) {
			s.found(n.Pos(), "sends on a package-level channel")
		}
		s.handOn(n.Value)
	case *ast.UnaryExpr:
		if n.Op == token.AND && s.global(n.X) {
			s.found(n.Pos(), "takes a package-level variable's address")
		}
	case *ast.CallExpr:
		s.call(n)
	case *ast.SelectorExpr:
		if n.Sel.Name == "Private" && isNamed(s.c.info.TypeOf(n.X), frameworkResource, "ModifyPlanResponse") {
			s.found(n.Pos(), "reaches the response's private state")
		}
	}
	return true
}

func (s *memoryScan) assigned(n *ast.AssignStmt) {
	for _, lhs := range n.Lhs {
		if s.global(lhs) {
			s.found(lhs.Pos(), "writes a package-level variable")
		}
	}
	s.handOnAll(n.Rhs)
}

func (s *memoryScan) stored(n *ast.CompositeLit) {
	for _, elt := range n.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			elt = kv.Value
		}
		s.handOn(elt)
	}
}

func (s *memoryScan) ranged(n *ast.RangeStmt) {
	if n.Value == nil || !s.global(n.X) {
		return
	}
	if id, ok := n.Value.(*ast.Ident); !ok || id.Name != "_" {
		s.handOn(n.Value)
	}
}

func (s *memoryScan) call(n *ast.CallExpr) {
	if (isCallTo(s.c.info, n.Fun, "", "delete") || isCallTo(s.c.info, n.Fun, "", "clear")) && len(n.Args) > 0 && s.global(n.Args[0]) {
		s.found(n.Pos(), "clears a package-level variable")
	}
	if !isCallTo(s.c.info, n.Fun, "", "len") && !isCallTo(s.c.info, n.Fun, "", "cap") {
		s.handOnAll(n.Args)
	}
	sel, ok := ast.Unparen(n.Fun).(*ast.SelectorExpr)
	if !ok {
		return
	}
	if sel.Sel.Name == "SetKey" {
		s.found(n.Pos(), "writes private state")
	}
	fn, ok := s.c.info.Uses[sel.Sel].(*types.Func)
	if !ok || !s.global(sel.X) || readsOnly(fn) {
		return
	}
	if recv := fn.Signature().Recv(); recv != nil && isPointer(recv.Type()) {
		s.found(n.Pos(), "calls a pointer method on a package-level variable")
	}
}

// sharesMemory says whether a copy of a t value can write the original: a
// map, slice, pointer, channel or interface, or a struct or array holding one.
// Another package's unexported fields don't count, since only that package's
// own API reaches them, as path.Path's steps.
func sharesMemory(pkg *types.Package, t types.Type) bool {
	if t == nil {
		return false
	}
	switch u := t.Underlying().(type) {
	case *types.Map, *types.Slice, *types.Pointer, *types.Chan, *types.Interface:
		return true
	case *types.Array:
		return sharesMemory(pkg, u.Elem())
	case *types.Struct:
		for i := range u.NumFields() {
			f := u.Field(i)
			if (f.Exported() || f.Pkg() == pkg) && sharesMemory(pkg, f.Type()) {
				return true
			}
		}
	}
	return false
}

// readsOnly says whether fn is a standard library pointer method documented
// not to change its receiver: any compiled regexp's, and a sync.Map's reads.
func readsOnly(fn *types.Func) bool {
	recv := fn.Signature().Recv()
	switch {
	case isNamed(recv.Type(), "regexp", "Regexp"):
		return true
	case isNamed(recv.Type(), "sync", "Map"):
		return fn.Name() == "Load" || fn.Name() == "Range"
	}
	return false
}

package provider

import (
	"context"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// TestEveryReplacementPlannedInCodeIsGuarded covers what the schema walk in
// TestEveryReplaceableResourceIsGuardedOrSaysWhy can't see: a replacement a
// resource adds to ModifyPlan's RequiresReplace in code rather than through
// an attribute's modifier. Reading the type-checked source, every write to
// that field has to be one of
//
//   - the scope's, modifyScopePlan or the project's planRegion, whose paths
//     are region and project, which ReplacingAttributes already counts;
//   - the guard's own, which passes the resource's answer through;
//   - code that only a guarded resource's ModifyPlan reaches, where the guard
//     reads the path back and refuses it;
//   - code that only the ModifyPlan of a resource in replacedWithoutAsking
//     reaches, which holds no tenant state and says why.
//
// So an unguarded resource can't plan a replacement of anything else without
// failing here, and being told to guard it or say why it needn't be.
func TestEveryReplacementPlannedInCodeIsGuarded(t *testing.T) {
	sites, offenders := codedReplacements(checkedProvider(t), exemptResourceTypes())
	t.Logf("writes to RequiresReplace checked: %d", sites)
	if sites == 0 {
		t.Fatal("found no write to RequiresReplace at all, so this test is reading the wrong source")
	}
	if len(offenders) > 0 {
		t.Errorf("a replacement planned in code outside the scope's has to come from a resource "+
			"whose ModifyPlan ends with guardPlan:\n  %s", strings.Join(offenders, "\n  "))
	}
}

// scopeReplacements are the functions allowed to plan a replacement on any
// resource, because the paths they add are region and project.
var scopeReplacements = map[string]bool{"modifyScopePlan": true, "*projectResource.planRegion": true}

// exemptResourceTypes is the Go type name of each registered resource listed in
// replacedWithoutAsking.
func exemptResourceTypes() map[string]bool {
	out := map[string]bool{}
	for _, newResource := range New("test")().Resources(context.Background()) {
		r := newResource()
		if _, exempt := replacedWithoutAsking[suffixOf(r)]; exempt {
			t := reflect.TypeOf(r)
			if t.Kind() == reflect.Pointer {
				t = t.Elem()
			}
			out[t.Name()] = true
		}
	}
	return out
}

func codedReplacements(c checkedPackage, exempt map[string]bool) (int, []string) {
	// The types whose ModifyPlan calls guardPlan.
	guarded := map[*types.TypeName]bool{}
	// Who mentions each function in this package.
	mentions := map[types.Object]map[types.Object]bool{}
	type site struct {
		owner types.Object
		at    token.Pos
	}
	var sites []site

	inspect := func(owner types.Object, root ast.Node) {
		ast.Inspect(root, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.Ident:
				obj := c.info.Uses[n]
				if f, ok := obj.(*types.Func); ok {
					obj = f.Origin()
				}
				if obj != nil && obj.Pkg() == c.pkg && (isFunc(obj) || obj.Parent() == c.pkg.Scope()) {
					if mentions[obj] == nil {
						mentions[obj] = map[types.Object]bool{}
					}
					mentions[obj][owner] = true
				}
			case *ast.CallExpr:
				if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "guardPlan" && owner.Name() == "ModifyPlan" {
					if recv := receiverOf(owner); recv != nil {
						guarded[recv] = true
					}
				}
			case *ast.AssignStmt:
				for _, lhs := range n.Lhs {
					if writesRequiresReplace(c.info, lhs) {
						sites = append(sites, site{owner, lhs.Pos()})
					}
				}
			}
			return true
		})
	}

	for _, f := range c.files {
		for _, decl := range f.Decls {
			for owner, body := range ownedBodies(c, decl) {
				inspect(owner, body)
			}
		}
	}

	// reachedOnlyFromGuarded says whether every way into obj starts at the
	// ModifyPlan of a guarded type, or at the guard itself.
	var reachedOnlyFromGuarded func(obj types.Object, seen map[types.Object]bool) bool
	reachedOnlyFromGuarded = func(obj types.Object, seen map[types.Object]bool) bool {
		if recv := receiverOf(obj); recv != nil && (guarded[recv] || exempt[recv.Name()]) && obj.Name() == "ModifyPlan" {
			return true
		}
		if seen[obj] || len(mentions[obj]) == 0 {
			return false
		}
		seen[obj] = true
		for from := range mentions[obj] {
			if !reachedOnlyFromGuarded(from, seen) {
				return false
			}
		}
		return true
	}

	var offenders []string
	for _, s := range sites {
		if scopeReplacements[describe(s.owner)] || reachedOnlyFromGuarded(s.owner, map[types.Object]bool{}) {
			continue
		}
		offenders = append(offenders, fmt.Sprintf("%s: in %s", c.fset.Position(s.at), describe(s.owner)))
	}
	sort.Strings(offenders)
	return len(sites), offenders
}

// writesRequiresReplace says whether lhs is a ModifyPlanResponse's
// RequiresReplace. An attribute modifier's response has a field of the same
// name, a bool, which is a different thing.
func writesRequiresReplace(info *types.Info, lhs ast.Expr) bool {
	sel, ok := ast.Unparen(lhs).(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "RequiresReplace" && isNamed(info.TypeOf(sel.X), frameworkResource, "ModifyPlanResponse")
}

func receiverOf(obj types.Object) *types.TypeName {
	fn, ok := obj.(*types.Func)
	if !ok || fn.Signature().Recv() == nil {
		return nil
	}
	t := fn.Signature().Recv().Type()
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	if named, ok := t.(*types.Named); ok {
		return named.Obj()
	}
	return nil
}

// ownedBodies is each function body in decl, and each value of a
// package-level variable, by what owns it: a function literal stored in a
// variable runs wherever the variable is mentioned.
func ownedBodies(c checkedPackage, decl ast.Decl) map[types.Object]ast.Node {
	out := map[types.Object]ast.Node{}
	switch decl := decl.(type) {
	case *ast.FuncDecl:
		if decl.Body != nil {
			out[c.info.Defs[decl.Name]] = decl.Body
		}
	case *ast.GenDecl:
		for _, spec := range decl.Specs {
			if vs, ok := spec.(*ast.ValueSpec); ok {
				for i, value := range vs.Values {
					out[c.info.Defs[vs.Names[min(i, len(vs.Names)-1)]]] = value
				}
			}
		}
	}
	return out
}

// guardSteps are the shared steps a guarded resource's methods call, as
// replace_guard_resource.go says, and what goes wrong without each.
var guardSteps = map[string][]string{
	"ModifyPlan": {"guardPlan"},
	"Create":     {"recordOptIn"},
	"Read":       {"recordOptIn"},
	"Update":     {"recordUpdatedOptIn", "onlyOptIn"},
}

// Follow the two shared operations only when their bodies defer the guard.
// Resolve the actual declaration so a different Read method cannot satisfy the check.
func scopedOptInCalls(c checkedPackage) map[*types.Func]string {
	out := make(map[*types.Func]string)
	for _, file := range c.files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			if obj, method := scopedGuardMethod(c, fn); method != "" {
				out[obj] = method
			}
		}
	}
	return out
}

func scopedGuardMethod(c checkedPackage, fn *ast.FuncDecl) (*types.Func, string) {
	obj, ok := c.info.Defs[fn.Name].(*types.Func)
	if !ok || !defersOptIn(c, fn.Body) {
		return nil, ""
	}
	switch recv := receiverOf(obj); {
	case recv != nil && recv.Name() == "scopedOps" && obj.Name() == "runCreate":
		return obj, "Create"
	case recv != nil && recv.Name() == "scopedOps" && obj.Name() == "Read":
		return obj, "Read"
	}
	return nil, ""
}

func defersOptIn(c checkedPackage, body *ast.BlockStmt) bool {
	for _, stmt := range body.List {
		if d, ok := stmt.(*ast.DeferStmt); ok {
			if id, ok := d.Call.Fun.(*ast.Ident); ok && c.info.Uses[id] == c.pkg.Scope().Lookup("recordOptIn") {
				return true
			}
		}
	}
	return false
}

func callsScopedOptIn(c checkedPackage, stmt ast.Stmt, method string, helpers map[*types.Func]string) bool {
	expr, ok := stmt.(*ast.ExprStmt)
	if !ok {
		return false
	}
	call, ok := expr.X.(*ast.CallExpr)
	if !ok {
		return false
	}
	var id *ast.Ident
	switch f := call.Fun.(type) {
	case *ast.Ident:
		id = f
	case *ast.SelectorExpr:
		id = f.Sel
	default:
		return false
	}
	fn, ok := c.info.Uses[id].(*types.Func)
	return ok && helpers[fn.Origin()] == method
}

// A resource that declares `allow_replace` takes every guard step, and no code
// reads a model's AllowReplace: the opt-in is configuration the platform never
// sees, which the shared steps alone carry into state.
func TestEveryGuardedResourceTakesEveryStep(t *testing.T) {
	c := checkedProvider(t)
	helpers := scopedOptInCalls(c)
	declares := map[string]bool{}
	calls := map[string]map[string]bool{}
	for _, f := range c.files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || fn.Recv == nil {
				continue
			}
			recv := receiverOf(c.info.Defs[fn.Name])
			if recv == nil {
				continue
			}
			key := recv.Name() + "." + fn.Name.Name
			calls[key] = map[string]bool{}
			for _, stmt := range fn.Body.List {
				if callsScopedOptIn(c, stmt, fn.Name.Name, helpers) {
					calls[key]["recordOptIn"] = true
				}
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					if id, ok := n.Fun.(*ast.Ident); ok {
						if id.Name == "declareReplacementGuard" && fn.Name.Name == "Schema" {
							declares[recv.Name()] = true
						}
						if c.info.Uses[id] == c.pkg.Scope().Lookup(id.Name) {
							calls[key][id.Name] = true
						}
					}
				case *ast.SelectorExpr:
					if n.Sel.Name == "AllowReplace" {
						if v, isVar := c.info.Uses[n.Sel].(*types.Var); isVar && v.IsField() {
							t.Errorf("%s reads AllowReplace", c.fset.Position(n.Pos()))
						}
					}
				}
				return true
			})
		}
	}
	if len(declares) != len(tenantStateResources) {
		t.Errorf("%d resources declare %s, want the %d tenant-state ones", len(declares), allowReplaceAttribute,
			len(tenantStateResources))
	}
	for typ := range declares {
		for method, steps := range guardSteps {
			for _, step := range steps {
				if !calls[typ+"."+method][step] {
					t.Errorf("%s.%s doesn't call %s", typ, method, step)
				}
			}
		}
	}
}

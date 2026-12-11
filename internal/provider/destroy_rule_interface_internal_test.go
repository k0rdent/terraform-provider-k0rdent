package provider

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"strings"
	"testing"
)

func concreteReceivers(c checkedPackage) []*types.Named {
	seen := map[*types.Named]bool{}
	var receivers []*types.Named
	add := func(t types.Type) {
		named, ok := types.Unalias(t).(*types.Named)
		if !ok || named.Obj().Pkg() != c.pkg || types.IsInterface(named) || seen[named] {
			return
		}
		if named.TypeParams().Len() > 0 && named.TypeArgs().Len() == 0 {
			return
		}
		seen[named] = true
		receivers = append(receivers, named)
	}
	for _, obj := range c.info.Defs {
		if name, ok := obj.(*types.TypeName); ok {
			add(name.Type())
		}
	}
	for _, instance := range c.info.Instances {
		add(instance.Type)
	}
	return receivers
}

type interfaceMethod struct {
	receiver *types.Interface
	method   *types.Func
}

// selectedInterface follows promoted methods to the field that supplies them.
func selectedInterface(sel *types.Selection) *types.Interface {
	recv := sel.Recv()
	path := sel.Index()
	for _, field := range path[:len(path)-1] {
		underlying := recv.Underlying()
		if ptr, ok := underlying.(*types.Pointer); ok {
			underlying = ptr.Elem().Underlying()
		}
		embedding, ok := underlying.(*types.Struct)
		if !ok {
			return nil
		}
		recv = embedding.Field(field).Type()
	}
	if iface, ok := recv.Underlying().(*types.Interface); ok {
		return iface
	}
	return nil
}

func (scan *destroyRuleScan) visitInterfaceMethod(owner types.Object, sel *types.Selection) {
	method, ok := sel.Obj().(*types.Func)
	if !ok {
		return
	}
	iface := selectedInterface(sel)
	if iface == nil {
		return
	}
	for _, target := range scan.interfaceTargets(interfaceMethod{iface, method}) {
		scan.graph.add(target, owner)
	}
}

// interfaceTargets uses the full receiver interface, including embedded methods.
func (scan *destroyRuleScan) interfaceTargets(call interfaceMethod) []*types.Func {
	if targets, ok := scan.dispatch[call]; ok {
		return targets
	}
	var targets []*types.Func
	seen := map[interfaceMethod]bool{}
	pending := []interfaceMethod{call}
	for len(pending) > 0 {
		next := pending[0]
		pending = pending[1:]
		if seen[next] {
			continue
		}
		seen[next] = true
		for _, sel := range scan.implementingMethods(next) {
			fn, ok := sel.Obj().(*types.Func)
			if !ok {
				continue
			}
			if embedded := selectedInterface(&sel); embedded != nil {
				pending = append(pending, interfaceMethod{embedded, fn})
			} else if fn.Pkg() == scan.source.pkg {
				targets = append(targets, fn.Origin())
			}
		}
	}
	scan.dispatch[call] = targets
	return targets
}

func (scan *destroyRuleScan) implementingMethods(call interfaceMethod) []types.Selection {
	var methods []types.Selection
	for _, named := range scan.receivers {
		var recv types.Type = named
		if !types.Implements(recv, call.receiver) {
			recv = types.NewPointer(named)
			if !types.Implements(recv, call.receiver) {
				continue
			}
		}
		if sel, ok := types.LookupSelection(recv, false, call.method.Pkg(), call.method.Name()); ok {
			methods = append(methods, sel)
		}
	}
	return methods
}

func TestDestroyRuleFollowsInterfaceDispatch(t *testing.T) {
	const source = `package provider

type DeleteRequest struct{}
type refDecider interface{ decide() }

type routedDecider struct{}
func (routedDecider) decide() { remove() }

type resource struct{}
func (resource) Delete(_ any, _ DeleteRequest, _ any) { routedDecider{}.decide() }

type target struct{}
func (target) Delete(_ any, _ DeleteRequest, _ any) {}
func remove() { target{}.Delete(nil, DeleteRequest{}, nil) }

var d refDecider = routedDecider{}
func (resource) Update() { d.decide() }
`
	c := checkedDestroyFixture(t, frameworkResource, source, nil)
	_, offenders := destroyRule(c)
	want := []string{"fixture.go:14:26: a call to a resource's Delete in remove"}
	if !slices.Equal(offenders, want) {
		t.Fatalf("offenders = %q, want %q", offenders, want)
	}
}

func TestDestroyRuleFollowsImportedInterfaceDispatch(t *testing.T) {
	const api = `package api
type Decider interface {
	Decide()
	Ready()
}
`
	const source = `package provider
import "example.com/api"

type DeleteRequest struct{}
type resource struct{}
type target struct{}
func (target) Delete(_ any, _ DeleteRequest, _ any) {}

type pointerDecider struct{}
func (*pointerDecider) Ready() {}
func (*pointerDecider) Decide() { target{}.Delete(nil, DeleteRequest{}, nil) }

type forwarded interface {
	Decide()
	available()
}
type wrapper struct{ forwarded }
func (wrapper) Ready() {}

type innerDecider struct{}
func (innerDecider) available() {}
func (innerDecider) Decide() { target{}.Delete(nil, DeleteRequest{}, nil) }

type partialDecider struct{}
func (partialDecider) Decide() { target{}.Delete(nil, DeleteRequest{}, nil) }

func (resource) Delete(_ any, _ DeleteRequest, _ any) {
	(&pointerDecider{}).Decide()
	innerDecider{}.Decide()
	partialDecider{}.Decide()
}

var d api.Decider = wrapper{innerDecider{}}
func (resource) Update() {
	decide := api.Decider.Decide
	decide(d)
}
`
	dep := checkedDestroyFixture(t, "example.com/api", api, nil)
	c := checkedDestroyFixture(t, frameworkResource, source, destroyFixtureImports{dep.pkg.Path(): dep.pkg})
	_, offenders := destroyRule(c)
	want := []string{
		"fixture.go:11:44: a call to a resource's Delete in *pointerDecider.Decide",
		"fixture.go:22:41: a call to a resource's Delete in innerDecider.Decide",
	}
	if !slices.Equal(offenders, want) {
		t.Fatalf("offenders = %q, want %q", offenders, want)
	}
}

func TestDestroyRuleChecksTypedSDKDeleteAndCancel(t *testing.T) {
	const methods = `package sdk
type Client struct{}
func (Client) DeleteNetwork() {}
func (Client) CancelCluster() {}
func (Client) GetNetwork() {}
`
	sdkPath := clientPackage + "/network"
	unrelatedPath := clientPackage + "neighbor"
	sdk := checkedDestroyFixture(t, sdkPath, methods, nil)
	neighbor := checkedDestroyFixture(t, unrelatedPath, methods, nil)
	action := checkedDestroyFixture(t, frameworkAction, "package action\ntype InvokeRequest struct{}", nil)
	source := fmt.Sprintf(`package provider
import (
	typed %q
	other %q
	%q
)
type DeleteRequest struct{}
type resource struct{}
func (resource) Delete(_ any, _ DeleteRequest, _ any) {
	typed.Client{}.DeleteNetwork()
	typed.Client{}.CancelCluster()
}
func (resource) Invoke(_ any, _ action.InvokeRequest, _ any) {
	typed.Client{}.CancelCluster()
	typed.Client{}.DeleteNetwork()
}
func (resource) Update() {
	_ = typed.Client{}.DeleteNetwork
	typed.Client{}.CancelCluster()
	typed.Client{}.GetNetwork()
	other.Client{}.DeleteNetwork()
}
`, sdkPath, unrelatedPath, frameworkAction)
	provider := checkedDestroyFixture(t, frameworkResource, source, destroyFixtureImports{
		sdkPath: sdk.pkg, unrelatedPath: neighbor.pkg, frameworkAction: action.pkg,
	})
	sites, offenders := destroyRule(provider)
	want := []string{"resource.Invoke", "resource.Update", "resource.Update"}
	if sites["a delete or cancel"] != 6 || len(offenders) != len(want) {
		t.Fatalf("sites = %v, offenders = %v, want six sites with three violations", sites, offenders)
	}
	for i, owner := range want {
		if !strings.HasSuffix(offenders[i], "a delete or cancel in "+owner) {
			t.Fatalf("violation %q should name %s", offenders[i], owner)
		}
	}
}

type destroyFixtureImports map[string]*types.Package

func (imports destroyFixtureImports) Import(path string) (*types.Package, error) {
	if pkg, ok := imports[path]; ok {
		return pkg, nil
	}
	return nil, fmt.Errorf("fixture has no package %s", path)
}

func checkedDestroyFixture(t *testing.T, path, source string, imports destroyFixtureImports) checkedPackage {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", source, 0)
	if err != nil {
		t.Fatal(err)
	}
	files := []*ast.File{file}
	info := destroyRuleTypeInfo()
	conf := types.Config{Importer: imports}
	pkg, err := conf.Check(path, fset, files, info)
	if err != nil {
		t.Fatal(err)
	}
	return checkedPackage{fset: fset, files: files, info: info, pkg: pkg}
}

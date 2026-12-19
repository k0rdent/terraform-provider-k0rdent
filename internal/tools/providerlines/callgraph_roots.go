package main

import (
	"go/ast"
	"go/types"
	"strings"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
)

const terraformFramework = "github.com/hashicorp/terraform-plugin-framework/"

type frameworkContract struct {
	interfaceType *types.Interface
	owner         int
}

type frameworkObject struct {
	interfaceName string
	owner         int
}

var frameworkObjects = map[string]frameworkObject{
	"resource":   {"Resource", resource},
	"datasource": {"DataSource", dataSource},
	"ephemeral":  {"EphemeralResource", otherObject},
	"list":       {"ListResource", otherObject},
	"action":     {"Action", otherObject},
	"function":   {"Function", otherObject},
	"provider":   {"Provider", otherObject},
}

func providerRoots(program *ssa.Program, packages []*packages.Package) map[*ssa.Function]int {
	contracts := frameworkContracts(packages)
	roots := make(map[*ssa.Function]int)
	for receiver := range receiverTypes(program, packages) {
		for _, contract := range contracts {
			if types.Implements(receiver, contract.interfaceType) {
				addContractRoots(program, receiver, contract, roots)
			}
		}
	}
	return roots
}

func frameworkContracts(pkgs []*packages.Package) []frameworkContract {
	var contracts []frameworkContract
	packages.Visit(pkgs, func(pkg *packages.Package) bool {
		if pkg.Types != nil {
			contracts = append(contracts, contractsInPackage(pkg.Types)...)
		}
		return true
	}, nil)
	return contracts
}

func contractsInPackage(pkg *types.Package) []frameworkContract {
	subpath, framework := strings.CutPrefix(pkg.Path(), terraformFramework)
	if !framework {
		return nil
	}
	var contracts []frameworkContract
	for _, name := range pkg.Scope().Names() {
		owner, relevant := contractOwner(subpath, name)
		if !relevant || !ast.IsExported(name) {
			continue
		}
		if contract, ok := pkg.Scope().Lookup(name).Type().Underlying().(*types.Interface); ok && contract.NumMethods() > 0 {
			contracts = append(contracts, frameworkContract{contract, owner})
		}
	}
	return contracts
}

func contractOwner(subpath, name string) (int, bool) {
	object, known := frameworkObjects[subpath]
	switch {
	case known && (name == object.interfaceName || strings.HasPrefix(name, object.interfaceName+"With")):
		return object.owner, true
	case known && name == "ConfigValidator":
		return nonCRUD, true
	case strings.HasSuffix(subpath, "/validator"), strings.HasSuffix(subpath, "/planmodifier"):
		return nonCRUD, true
	case subpath == "function" && strings.HasSuffix(name, "ParameterValidator"):
		return nonCRUD, true
	default:
		return 0, false
	}
}

func receiverTypes(program *ssa.Program, pkgs []*packages.Package) map[types.Type]bool {
	subtree := make(map[string]bool, len(pkgs))
	receivers := make(map[types.Type]bool)
	for _, pkg := range pkgs {
		subtree[pkg.PkgPath] = true
		for _, name := range pkg.Types.Scope().Names() {
			if named, ok := pkg.Types.Scope().Lookup(name).(*types.TypeName); ok && !named.IsAlias() {
				addReceiver(receivers, named.Type())
			}
		}
	}
	for _, candidate := range program.RuntimeTypes() {
		candidate = types.Unalias(candidate)
		if pointer, ok := candidate.(*types.Pointer); ok {
			candidate = types.Unalias(pointer.Elem())
		}
		if typ, ok := candidate.(*types.Named); ok && typ.Obj().Pkg() != nil && subtree[typ.Obj().Pkg().Path()] {
			addReceiver(receivers, typ)
		}
	}
	return receivers
}

func addReceiver(receivers map[types.Type]bool, candidate types.Type) {
	named, ok := candidate.(*types.Named)
	if ok && !types.IsInterface(named) && named.TypeArgs().Len() == named.TypeParams().Len() {
		// The pointer method set covers both value and pointer methods.
		receivers[types.NewPointer(named)] = true
	}
}

func addContractRoots(program *ssa.Program, receiver types.Type, contract frameworkContract, roots map[*ssa.Function]int) {
	methods := program.MethodSets.MethodSet(receiver)
	for i := range contract.interfaceType.NumMethods() {
		method := contract.interfaceType.Method(i)
		if selection := methods.Lookup(method.Pkg(), method.Name()); selection != nil {
			roots[program.MethodValue(selection)] = methodOwner(method.Name(), contract.owner)
		}
	}
}

func methodOwner(method string, owner int) int {
	if owner == nonCRUD {
		return nonCRUD
	}
	switch method {
	case "Create", "Read", "Update", "Delete", "ImportState", "Metadata", "Configure", "Open", "Renew", "Close", "Invoke", "List", "Run":
		return owner
	case "Resources":
		return resource
	case "DataSources":
		return dataSource
	case "EphemeralResources", "ListResources", "Actions", "Functions", "StateStores":
		return otherObject
	default:
		return nonCRUD
	}
}

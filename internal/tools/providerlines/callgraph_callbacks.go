package main

import (
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
)

type libraryBoundary struct {
	module   map[*types.Package]bool
	incoming map[*ssa.Function][]*ssa.CallCommon
	stored   map[ssa.Value][]ssa.Value
	indexed  map[ssa.Value][]ssa.Value
	members  map[ssa.Value][]aggregateMember
}

func newLibraryBoundary(pkgs []*packages.Package, functions map[*ssa.Function]bool) libraryBoundary {
	boundary := libraryBoundary{
		module:   make(map[*types.Package]bool),
		incoming: make(map[*ssa.Function][]*ssa.CallCommon),
		stored:   make(map[ssa.Value][]ssa.Value),
		indexed:  make(map[ssa.Value][]ssa.Value),
		members:  make(map[ssa.Value][]aggregateMember),
	}
	for _, pkg := range pkgs {
		boundary.module[pkg.Types] = true
	}
	for fn := range functions {
		visitInstructions(fn, boundary.rememberValueFlow)
	}
	return boundary
}

func (boundary libraryBoundary) rememberValueFlow(instr ssa.Instruction) {
	switch site := instr.(type) {
	case ssa.CallInstruction:
		call := site.Common()
		if callee := call.StaticCallee(); callee != nil && boundary.localFunction(callee) {
			boundary.incoming[callee] = append(boundary.incoming[callee], call)
		}
	case *ssa.Store:
		boundary.stored[site.Addr] = append(boundary.stored[site.Addr], site.Val)
		if interfaceArgument(site.Val.Type()) {
			if index, ok := site.Addr.(*ssa.IndexAddr); ok {
				boundary.indexed[index.X] = append(boundary.indexed[index.X], site.Val)
			}
		}
	case *ssa.FieldAddr:
		if structure := fieldStructure(site); structure != nil {
			boundary.members[site.X] = append(boundary.members[site.X], aggregateMember{value: site, structure: structure, field: site.Field})
		}
	case *ssa.IndexAddr:
		boundary.members[site.X] = append(boundary.members[site.X], aggregateMember{value: site})
	case *ssa.MapUpdate:
		boundary.members[site.Map] = append(boundary.members[site.Map], aggregateMember{value: site.Key, mapKey: true}, aggregateMember{value: site.Value})
	}
}

func visitInstructions(fn *ssa.Function, visit func(ssa.Instruction)) {
	for _, block := range fn.Blocks {
		for _, instr := range block.Instrs {
			visit(instr)
		}
	}
}

func (boundary libraryBoundary) localFunction(fn *ssa.Function) bool {
	if fn.Pkg != nil && boundary.module[fn.Pkg.Pkg] {
		return true
	}
	object := fn.Object()
	return object != nil && boundary.module[object.Pkg()]
}

// Follow the methods a library can call through the exposed interface. A
// conversion by itself proves nothing about a call: Terraform registration
// returns interface values and its lifecycle methods already have roots.
func (boundary libraryBoundary) callbackMethods(fn *ssa.Function) []*ssa.Function {
	var methods []*ssa.Function
	visitInstructions(fn, func(instr ssa.Instruction) {
		for _, value := range boundary.exposedValues(instr) {
			methods = append(methods, boundary.valueMethods(fn.Prog, value)...)
		}
		methods = append(methods, boundary.dynamicMethods(fn.Prog, instr)...)
	})
	// The library can also invoke methods on interface values returned by
	// these callbacks. Tie that reachability to the original handoff.
	var reached []*ssa.Function
	seen := make(map[*ssa.Function]bool)
	for len(methods) > 0 {
		callback := methods[len(methods)-1]
		methods = methods[:len(methods)-1]
		if seen[callback] {
			continue
		}
		seen[callback] = true
		reached = append(reached, callback)
		visitReturns(callback, func(results []ssa.Value) {
			for _, value := range results {
				methods = append(methods, boundary.valueMethods(fn.Prog, value)...)
			}
		})
	}
	return reached
}

func (boundary libraryBoundary) exposedValues(instr ssa.Instruction) []ssa.Value {
	switch site := instr.(type) {
	case ssa.CallInstruction:
		call := site.Common()
		if callee := call.StaticCallee(); callee != nil && !boundary.localFunction(callee) {
			return call.Args
		}
	case *ssa.Store:
		if addr, ok := site.Addr.(*ssa.FieldAddr); ok && boundary.externalField(addr) {
			return []ssa.Value{site.Val}
		}
	}
	return nil
}

func (boundary libraryBoundary) externalField(addr *ssa.FieldAddr) bool {
	structure := fieldStructure(addr)
	if structure == nil {
		return false
	}
	field := structure.Field(addr.Field)
	return field.Pkg() != nil && !boundary.module[field.Pkg()]
}

func fieldStructure(addr *ssa.FieldAddr) *types.Struct {
	pointer, ok := addr.X.Type().Underlying().(*types.Pointer)
	if !ok {
		return nil
	}
	if structure, ok := pointer.Elem().Underlying().(*types.Struct); ok {
		return structure
	}
	return nil
}

func (boundary libraryBoundary) valueMethods(program *ssa.Program, value ssa.Value) []*ssa.Function {
	contract := nonemptyInterface(value)
	if contract == nil {
		return nil
	}
	var methods []*ssa.Function
	boundary.concreteValues(value, make(map[ssa.Value]bool), func(receiver types.Type) {
		if boundary.localReceiver(receiver) {
			methods = append(methods, methodsForInterface(program, receiver, contract)...)
		}
	})
	return methods
}

func nonemptyInterface(value ssa.Value) *types.Interface {
	contract, ok := value.Type().Underlying().(*types.Interface)
	if ok && contract.NumMethods() > 0 {
		return contract
	}
	return nil
}

func (boundary libraryBoundary) concreteValues(value ssa.Value, seen map[ssa.Value]bool, visit func(types.Type)) {
	boundary.traceConcrete(value, seen, callbackFlow{}, func(concrete ssa.Value) { visit(concrete.Type()) })
}

type callbackFlow struct {
	walk     aggregateWalk
	unwrap   bool
	receiver *ssa.Parameter
	argument ssa.Value
}

func (boundary libraryBoundary) traceConcrete(value ssa.Value, seen map[ssa.Value]bool, flow callbackFlow, visit func(ssa.Value)) {
	if seen[value] {
		return
	}
	seen[value] = true
	next := func(source ssa.Value) { boundary.traceConcrete(source, seen, flow, visit) }
	for _, item := range boundary.indexed[value] {
		next(item)
	}
	if flow.walk != walkNone {
		boundary.aggregateValues(value, flow.walk, next)
	}
	boundary.traceOperands(value, flow, next, visit)
}

func (boundary libraryBoundary) traceOperands(value ssa.Value, flow callbackFlow, next, visit func(ssa.Value)) {
	switch source := value.(type) {
	case *ssa.MakeInterface:
		visit(source.X)
		if flow.walk != walkNone {
			next(source.X)
		}
	case *ssa.ChangeInterface:
		next(source.X)
	case *ssa.Slice:
		next(source.X)
	case *ssa.Phi:
		for _, edge := range source.Edges {
			next(edge)
		}
	case *ssa.Parameter:
		boundary.argumentValues(source, flow, next)
	case *ssa.Call:
		traceCallOperands(source, flow.unwrap, next)
	case *ssa.Extract:
		if call, ok := source.Tuple.(*ssa.Call); ok {
			visitCallResults(call, source.Index, next)
		}
	case *ssa.Field:
		boundary.fieldValues(source.X, source.Field, flow, next)
	case *ssa.UnOp:
		boundary.traceLoadOperands(source, flow, next)
	}
}

func traceCallOperands(source *ssa.Call, unwrap bool, visit func(ssa.Value)) {
	if !unwrap || !wrapsErrors(source.Common()) {
		visitCallFlow(source, visit)
		return
	}
	for _, arg := range source.Common().Args {
		if interfaceArgument(arg.Type()) {
			visit(arg)
		}
	}
}

func (boundary libraryBoundary) traceLoadOperands(source *ssa.UnOp, flow callbackFlow, visit func(ssa.Value)) {
	if source.Op != token.MUL {
		return
	}
	for _, stored := range boundary.stored[source.X] {
		visit(stored)
	}
	if address, ok := source.X.(*ssa.FieldAddr); ok {
		boundary.fieldValues(address.X, address.Field, flow, visit)
	}
	if flow.walk != walkNone {
		visit(source.X)
	}
}

func (boundary libraryBoundary) argumentValues(parameter *ssa.Parameter, flow callbackFlow, visit func(ssa.Value)) {
	if parameter == flow.receiver {
		visit(flow.argument)
	}
	boundary.parameterValues(parameter, visit)
}

func (boundary libraryBoundary) fieldValues(value ssa.Value, field int, flow callbackFlow, visit func(ssa.Value)) {
	seen := map[ssa.Value]bool{}
	var inspect func(ssa.Value)
	inspect = func(value ssa.Value) {
		if seen[value] {
			return
		}
		seen[value] = true
		boundary.visitFieldStores(value, field, visit)
		for _, stored := range boundary.stored[value] {
			inspect(stored)
		}
		boundary.fieldReceivers(value, flow, inspect)
	}
	inspect(value)
}

func (boundary libraryBoundary) visitFieldStores(value ssa.Value, field int, visit func(ssa.Value)) {
	for _, member := range boundary.members[value] {
		if member.structure == nil || member.field != field {
			continue
		}
		for _, stored := range boundary.stored[member.value] {
			visit(stored)
		}
	}
}

func (boundary libraryBoundary) fieldReceivers(value ssa.Value, flow callbackFlow, visit func(ssa.Value)) {
	switch source := value.(type) {
	case *ssa.UnOp:
		if source.Op == token.MUL {
			visit(source.X)
		}
	case *ssa.Parameter:
		boundary.argumentValues(source, flow, visit)
	case *ssa.Phi:
		for _, edge := range source.Edges {
			visit(edge)
		}
	case *ssa.Call:
		visitCallFlow(source, visit)
	}
}

func visitCallFlow(call *ssa.Call, visit func(ssa.Value)) {
	if builtin, ok := call.Common().Value.(*ssa.Builtin); ok && builtin.Name() == "append" {
		for _, arg := range call.Common().Args {
			visit(arg)
		}
		return
	}
	visitCallResults(call, 0, visit)
}

func (boundary libraryBoundary) parameterValues(parameter *ssa.Parameter, visit func(ssa.Value)) {
	fn := parameter.Parent()
	index := slices.Index(fn.Params, parameter)
	for _, call := range boundary.incoming[fn] {
		visit(call.Args[index])
	}
}

func visitCallResults(call *ssa.Call, index int, visit func(ssa.Value)) {
	if fn := call.Common().StaticCallee(); fn != nil {
		visitReturns(fn, func(results []ssa.Value) { visit(results[index]) })
	}
}

func visitReturns(fn *ssa.Function, visit func([]ssa.Value)) {
	visitInstructions(fn, func(instr ssa.Instruction) {
		if result, ok := instr.(*ssa.Return); ok {
			visit(result.Results)
		}
	})
}

func (boundary libraryBoundary) localReceiver(receiver types.Type) bool {
	receiver = types.Unalias(receiver)
	if pointer, ok := receiver.(*types.Pointer); ok {
		receiver = types.Unalias(pointer.Elem())
	}
	named, ok := receiver.(*types.Named)
	return ok && boundary.module[named.Obj().Pkg()]
}

func methodsForInterface(program *ssa.Program, receiver types.Type, contract *types.Interface) []*ssa.Function {
	var targets []*ssa.Function
	methods := program.MethodSets.MethodSet(receiver)
	for i := range contract.NumMethods() {
		method := contract.Method(i)
		if selection := methods.Lookup(method.Pkg(), method.Name()); selection != nil {
			targets = append(targets, program.MethodValue(selection))
		}
	}
	return targets
}

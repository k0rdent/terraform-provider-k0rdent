package main

import (
	"go/constant"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/ssa"
)

const (
	errorsLibrary = "errors"
	unwrapName    = "Unwrap"
)

var errorType = types.Universe.Lookup("error").Type()

var errorHooks = map[string]*types.Interface{
	"Is": errorHook("Is", errorType, types.Typ[types.Bool]),
	"As": errorHook("As", types.Universe.Lookup("any").Type(), types.Typ[types.Bool]),
}

var unwrapError = errorHook(unwrapName, nil, errorType)
var unwrapErrors = errorHook(unwrapName, nil, types.NewSlice(errorType))

func errorHook(name string, parameter, result types.Type) *types.Interface {
	value := func(typ types.Type) *types.Var { return types.NewParam(token.NoPos, nil, "", typ) }
	var input *types.Tuple
	if parameter != nil {
		input = types.NewTuple(value(parameter))
	}
	return methodContract(name, input, types.NewTuple(value(result)))
}

func (boundary libraryBoundary) errorMethods(program *ssa.Program, callee *ssa.Function, args []ssa.Value) []*ssa.Function {
	if origin := callee.Origin(); origin != nil {
		callee = origin
	}
	name := callee.Name()
	if name == "AsType" {
		name = "As"
	}
	hook := errorHooks[name]
	if len(args) == 0 || hook == nil && name != unwrapName {
		return nil
	}
	search := errorCallbacks{
		boundary: boundary,
		program:  program,
		hook:     hook,
		seen:     make(map[unwrapCall]bool),
	}
	boundary.traceConcrete(args[0], map[ssa.Value]bool{}, callbackFlow{unwrap: hook != nil}, search.visit)
	return search.methods
}

type unwrapCall struct {
	method   *ssa.Function
	receiver ssa.Value
}

type errorCallbacks struct {
	boundary libraryBoundary
	program  *ssa.Program
	hook     *types.Interface
	seen     map[unwrapCall]bool
	methods  []*ssa.Function
}

func (search *errorCallbacks) visit(value ssa.Value) {
	receiver := value.Type()
	find := func(contract *types.Interface) []*ssa.Function {
		return search.boundary.dynamicReceiverMethods(search.program, receiver, []*types.Interface{contract})
	}
	unwrap := find(unwrapError)
	if search.hook != nil {
		search.methods = append(search.methods, find(search.hook)...)
		unwrap = append(unwrap, find(unwrapErrors)...)
	}
	for _, method := range unwrap {
		call := unwrapCall{method, value}
		if search.seen[call] {
			continue
		}
		search.seen[call] = true
		search.methods = append(search.methods, method)
		search.followUnwrap(method, value)
	}
}

func (search *errorCallbacks) followUnwrap(method *ssa.Function, value ssa.Value) {
	if search.hook == nil || len(method.Params) == 0 {
		return
	}
	flow := callbackFlow{unwrap: true, receiver: method.Params[0], argument: value}
	visitReturns(method, func(results []ssa.Value) {
		search.boundary.traceConcrete(results[0], map[ssa.Value]bool{}, flow, search.visit)
	})
}

func wrapsErrors(call *ssa.CallCommon) bool {
	callee := call.StaticCallee()
	if callee == nil || callee.Pkg == nil {
		return false
	}
	switch callee.Pkg.Pkg.Path() {
	case errorsLibrary:
		return callee.Name() == "Join"
	case formatLibrary:
		if callee.Name() != "Errorf" {
			return false
		}
		format, ok := call.Args[0].(*ssa.Const)
		// An unknown format may wrap. A known format without a w after
		// a percent sign cannot, including when it uses positional verbs.
		if !ok {
			return true
		}
		_, verbs, _ := strings.Cut(constant.StringVal(format.Value), "%")
		return strings.ContainsRune(verbs, 'w')
	default:
		return false
	}
}

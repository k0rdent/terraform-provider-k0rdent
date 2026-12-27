package main

import (
	"go/types"
	"reflect"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"
)

type aggregateWalk string

const (
	walkNone   aggregateWalk = ""
	walkFormat aggregateWalk = "fmt"
	walkJSON   aggregateWalk = "json"
	walkXML    aggregateWalk = "xml"
	walkGob    aggregateWalk = "gob"
)

type walkType struct {
	typ         types.Type
	addressable bool
	root        bool
}

type aggregateMember struct {
	value     ssa.Value
	structure *types.Struct
	field     int
	mapKey    bool
}

func (boundary libraryBoundary) aggregateValues(value ssa.Value, mode aggregateWalk, visit func(ssa.Value)) {
	for _, stored := range boundary.stored[value] {
		visit(stored)
	}
	for _, member := range boundary.members[value] {
		if member.mapKey && mode != walkFormat && mode != walkGob {
			continue
		}
		if member.structure == nil || walkField(member.structure, member.field, mode) {
			visit(member.value)
		}
	}
}

func (boundary libraryBoundary) walkMethods(program *ssa.Program, receiver types.Type, contracts []*types.Interface, mode aggregateWalk, seen map[walkType]bool) []*ssa.Function {
	if mode == walkNone {
		return boundary.dynamicReceiverMethods(program, receiver, contracts)
	}
	search := aggregateCallbacks{boundary: boundary, program: program, contracts: contracts, mode: mode, seen: seen}
	search.visit(receiver, false, true)
	return search.methods
}

type aggregateCallbacks struct {
	boundary  libraryBoundary
	program   *ssa.Program
	contracts []*types.Interface
	mode      aggregateWalk
	seen      map[walkType]bool
	methods   []*ssa.Function
}

func (search *aggregateCallbacks) visit(typ types.Type, addressable, root bool) {
	key := walkType{typ, addressable, root}
	if search.seen[key] {
		return
	}
	search.seen[key] = true
	contracts := search.contracts
	if search.mode == walkJSON && !root {
		// Slog can consult Error and LogValue on its initial value.
		// Below that value, its JSON encoder only consults codecs.
		contracts = jsonValueContracts(contracts)
	}
	search.methods = append(search.methods, search.boundary.dynamicReceiverMethods(search.program, typ, contracts)...)
	_, pointer := typ.Underlying().(*types.Pointer)
	if addressable && !pointer && !types.IsInterface(typ) && search.mode != walkFormat {
		search.methods = append(search.methods, search.boundary.dynamicReceiverMethods(search.program, types.NewPointer(typ), contracts)...)
	}
	search.visitMembers(typ.Underlying(), addressable, root, contracts)
}

func (search *aggregateCallbacks) visitMembers(underlying types.Type, addressable, root bool, contracts []*types.Interface) {
	switch shape := underlying.(type) {
	case *types.Pointer:
		if search.mode != walkFormat || root && formatDereferences(shape.Elem()) {
			search.visit(shape.Elem(), true, false)
		}
	case *types.Slice:
		search.visit(shape.Elem(), true, false)
	case *types.Array:
		search.visit(shape.Elem(), addressable, false)
	case *types.Map:
		search.visitMapping(shape, contracts)
	case *types.Struct:
		for i := range shape.NumFields() {
			if walkField(shape, i, search.mode) {
				search.visit(shape.Field(i).Type(), addressable, false)
			}
		}
	}
}

func (search *aggregateCallbacks) visitMapping(shape *types.Map, contracts []*types.Interface) {
	if search.mode == walkXML {
		return
	}
	if search.mode == walkJSON {
		search.methods = append(search.methods, search.boundary.jsonKeyMethods(search.program, shape.Key(), contracts)...)
	} else {
		search.visit(shape.Key(), false, false)
	}
	search.visit(shape.Elem(), slices.ContainsFunc(contracts, decodeContract), false)
}

func decodeContract(contract *types.Interface) bool {
	name := contract.Method(0).Name()
	return strings.HasPrefix(name, "Unmarshal") || name == "GobDecode"
}

func walkField(shape *types.Struct, i int, mode aggregateWalk) bool {
	if mode == walkFormat || mode == walkGob {
		return shape.Field(i).Exported()
	}
	return shape.Field(i).Exported() && reflect.StructTag(shape.Tag(i)).Get(string(mode)) != "-"
}

func formatDereferences(typ types.Type) bool {
	switch typ.Underlying().(type) {
	case *types.Array, *types.Slice, *types.Struct, *types.Map:
		return true
	default:
		return false
	}
}

func jsonValueContracts(contracts []*types.Interface) []*types.Interface {
	if !slices.ContainsFunc(contracts, isSlogContract) {
		return contracts
	}
	return slices.DeleteFunc(slices.Clone(contracts), isSlogContract)
}

func isSlogContract(contract *types.Interface) bool {
	switch contract.Method(0).Name() {
	case "LogValue", "Error":
		return true
	default:
		return false
	}
}

func (boundary libraryBoundary) jsonKeyMethods(program *ssa.Program, key types.Type, contracts []*types.Interface) []*ssa.Function {
	var methods []*ssa.Function
	for _, contract := range contracts {
		switch contract {
		case encodingContracts[textMarshaler]:
			if basic, ok := key.Underlying().(*types.Basic); !ok || basic.Info()&types.IsString == 0 {
				methods = append(methods, boundary.dynamicReceiverMethods(program, key, []*types.Interface{contract})...)
			}
		case encodingContracts[textUnmarshaler]:
			methods = append(methods, boundary.dynamicReceiverMethods(program, types.NewPointer(key), []*types.Interface{contract})...)
		}
	}
	return methods
}

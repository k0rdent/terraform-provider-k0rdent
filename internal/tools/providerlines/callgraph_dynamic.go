package main

import (
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"
)

type callbackContract struct {
	path, name string
}

type libraryDispatch struct {
	calls     []string
	contracts []callbackContract
	walk      aggregateWalk
}

const (
	formatLibrary   = "fmt"
	codecLibrary    = "encoding"
	jsonLibrary     = "encoding/json"
	xmlLibrary      = "encoding/xml"
	gobLibrary      = "encoding/gob"
	marshalerName   = "Marshaler"
	unmarshalerName = "Unmarshaler"
	textMarshaler   = "TextMarshaler"
	textUnmarshaler = "TextUnmarshaler"
	encodeCall      = "Encode"
	decodeCall      = "Decode"
)

var formatContracts = []callbackContract{{formatLibrary, "Formatter"}, {formatLibrary, "GoStringer"}, {formatLibrary, "Stringer"}, {"", "error"}}

// These contracts use only predeclared types. A library can use them in
// its implementation without importing encoding in its export data.
var encodingContracts = map[string]*types.Interface{
	"BinaryMarshaler":   byteCodecContract("MarshalBinary", false),
	"BinaryUnmarshaler": byteCodecContract("UnmarshalBinary", true),
	textMarshaler:       byteCodecContract("MarshalText", false),
	textUnmarshaler:     byteCodecContract("UnmarshalText", true),
}

func byteCodecContract(method string, decodes bool) *types.Interface {
	bytes := types.NewParam(token.NoPos, nil, "", types.NewSlice(types.Universe.Lookup("byte").Type()))
	failure := types.NewParam(token.NoPos, nil, "", types.Universe.Lookup("error").Type())
	var input, output *types.Tuple
	if decodes {
		input, output = types.NewTuple(bytes), types.NewTuple(failure)
	} else {
		output = types.NewTuple(bytes, failure)
	}
	return methodContract(method, input, output)
}

func methodContract(method string, input, output *types.Tuple) *types.Interface {
	signature := types.NewSignatureType(nil, nil, nil, input, output, false)
	return types.NewInterfaceType([]*types.Func{types.NewFunc(token.NoPos, nil, method, signature)}, nil).Complete()
}

// These standard library entry points use runtime interface assertions on
// their any arguments. Keep the assertion contracts scoped to callers that
// perform them so handing a value to reflect does not expose its methods.
var dynamicLibraries = map[string][]libraryDispatch{
	formatLibrary: {
		{[]string{"Append", "Appendf", "Appendln", "Errorf", "Fprint", "Fprintf", "Fprintln", "Print", "Printf", "Println", "Sprint", "Sprintf", "Sprintln"}, formatContracts, walkFormat},
		{[]string{"Fscan", "Fscanf", "Fscanln", "Scan", "Scanf", "Scanln", "Sscan", "Sscanf", "Sscanln"}, []callbackContract{{formatLibrary, "Scanner"}}, walkNone},
	},
	"log": {{[]string{"Fatal", "Fatalf", "Fatalln", "Panic", "Panicf", "Panicln", "Print", "Printf", "Println"}, formatContracts, walkFormat}},
	"log/slog": {{
		[]string{"Any", "AnyValue", "With", "Log", "Debug", "DebugContext", "Info", "InfoContext", "Warn", "WarnContext", "Error", "ErrorContext"},
		[]callbackContract{{"log/slog", "LogValuer"}, {jsonLibrary, marshalerName}, {codecLibrary, textMarshaler}, {"", "error"}},
		walkJSON,
	}},
	jsonLibrary: {
		{[]string{"Marshal", "MarshalIndent", encodeCall}, []callbackContract{{jsonLibrary, marshalerName}, {codecLibrary, textMarshaler}}, walkJSON},
		{[]string{"Unmarshal", decodeCall}, []callbackContract{{jsonLibrary, unmarshalerName}, {codecLibrary, textUnmarshaler}}, walkJSON},
	},
	xmlLibrary: {
		{[]string{"Marshal", "MarshalIndent", encodeCall, "EncodeElement"}, []callbackContract{{xmlLibrary, marshalerName}, {xmlLibrary, "MarshalerAttr"}, {codecLibrary, textMarshaler}}, walkXML},
		{[]string{"Unmarshal", decodeCall, "DecodeElement"}, []callbackContract{{xmlLibrary, unmarshalerName}, {xmlLibrary, "UnmarshalerAttr"}, {codecLibrary, textUnmarshaler}}, walkXML},
	},
	gobLibrary: {
		{[]string{encodeCall, "EncodeValue"}, []callbackContract{{gobLibrary, "GobEncoder"}, {codecLibrary, "BinaryMarshaler"}}, walkGob},
		{[]string{decodeCall, "DecodeValue"}, []callbackContract{{gobLibrary, "GobDecoder"}, {codecLibrary, "BinaryUnmarshaler"}}, walkGob},
	},
	"database/sql": {
		{[]string{"Exec", "ExecContext", "Query", "QueryContext", "QueryRow", "QueryRowContext"}, []callbackContract{{"database/sql/driver", "Valuer"}}, walkNone},
		{[]string{"Scan"}, []callbackContract{{"database/sql", "Scanner"}}, walkNone},
	},
}

func dynamicContracts(program *ssa.Program, callee *ssa.Function) ([]*types.Interface, aggregateWalk) {
	if callee == nil || callee.Pkg == nil {
		return nil, walkNone
	}
	for _, dispatch := range dynamicLibraries[callee.Pkg.Pkg.Path()] {
		if slices.Contains(dispatch.calls, callee.Name()) {
			var contracts []*types.Interface
			for _, spec := range dispatch.contracts {
				if contract := spec.resolve(program); contract != nil {
					contracts = append(contracts, contract)
				}
			}
			return contracts, dispatch.walk
		}
	}
	return nil, walkNone
}

func (spec callbackContract) resolve(program *ssa.Program) *types.Interface {
	if spec.path == codecLibrary {
		return encodingContracts[spec.name]
	}
	scope := types.Universe
	if spec.path != "" {
		pkg := program.ImportedPackage(spec.path)
		if pkg == nil {
			return nil
		}
		scope = pkg.Pkg.Scope()
	}
	if name := scope.Lookup(spec.name); name != nil {
		if contract, ok := name.Type().Underlying().(*types.Interface); ok {
			return contract
		}
	}
	return nil
}

func (boundary libraryBoundary) dynamicMethods(program *ssa.Program, instr ssa.Instruction) []*ssa.Function {
	call, ok := instr.(ssa.CallInstruction)
	if !ok {
		return nil
	}
	site := call.Common()
	callee := site.StaticCallee()
	if callee != nil && callee.Package() != nil && callee.Package().Pkg.Path() == errorsLibrary {
		return boundary.errorMethods(program, callee, site.Args)
	}
	contracts, walk := dynamicContracts(program, callee)
	if len(contracts) == 0 {
		return nil
	}
	var methods []*ssa.Function
	seen := make(map[ssa.Value]bool)
	typesSeen := make(map[walkType]bool)
	for _, arg := range site.Args {
		if interfaceArgument(arg.Type()) {
			boundary.traceConcrete(arg, seen, callbackFlow{walk: walk}, func(receiver ssa.Value) {
				methods = append(methods, boundary.walkMethods(program, receiver.Type(), contracts, walk, typesSeen)...)
			})
		}
	}
	return methods
}

func (boundary libraryBoundary) dynamicReceiverMethods(program *ssa.Program, receiver types.Type, contracts []*types.Interface) []*ssa.Function {
	if !boundary.localReceiver(receiver) {
		return nil
	}
	var targets []*ssa.Function
	for _, contract := range contracts {
		if types.Implements(receiver, contract) {
			targets = append(targets, methodsForInterface(program, receiver, contract)...)
		}
	}
	return targets
}

func interfaceArgument(typ types.Type) bool {
	if slice, ok := typ.Underlying().(*types.Slice); ok {
		typ = slice.Elem()
	}
	return types.IsInterface(typ)
}

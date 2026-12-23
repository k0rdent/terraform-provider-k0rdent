package main

import (
	"testing"
)

func TestDynamicLibraryCallbacksFollowTheirTypedContracts(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	copyGraphDependencies(t, repo)
	const file = "internal/provider/contracts.go"
	writeGraphFixture(t, repo, file, dynamicCallbackFixture)
	reached, err := providerReachability(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{
		"func (printer) String(", "func (refusal) Error(", "func (formatter) Format(", "func (goPrinter) GoString(",
		"func (arrayPrinter) String(", "func (fieldPrinter) String(", "func (mapError) Error(", "func (interfaceField) String(",
		"func (*scanner) Scan(", "func (jsonOutput) MarshalJSON(", "func (*jsonInput) UnmarshalJSON(",
		"func (jsonField) MarshalJSON(", "func (*jsonMapInput) UnmarshalJSON(", "func (interfaceJSON) MarshalJSON(",
		"func (textOutput) MarshalText(", "func (*textInput) UnmarshalText(", "func (logValue) LogValue(",
		"func (gobOutput) GobEncode(", "func (*gobInput) GobDecode(", "func (binaryOutput) MarshalBinary(", "func (*binaryInput) UnmarshalBinary(",
		"func (customError) Is(", "func (customError) As(", "func (w errorWrapper) Unwrap(", "func (errorGroup) Unwrap(",
	} {
		checkGraphBody(t, dynamicCallbackFixture, reached[file], method, shares{1})
	}
	for _, method := range []string{
		"func (signatureMismatch) String(", "func (reflectionOnly) String(", "func (hiddenPrinter) String(",
		"func (skippedJSON) MarshalJSON(", "func (onlyTarget) Is(",
	} {
		if _, found := findGraphBody(dynamicCallbackFixture, reached[file], method); found {
			t.Errorf("%s was reached without a matching library callback contract", method)
		}
	}
}

const dynamicCallbackFixture = `package provider

import (
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"

	"github.com/hashicorp/terraform-plugin-framework/resource"
)

type example struct{}

func (example) Create(context.Context, resource.CreateRequest, *resource.CreateResponse) {
	args := []any{printer{}, refusal{}}
	args = append(args, formatter{}, goPrinter{}, signatureMismatch{})
	_ = fmt.Sprintf("%v %v %v %#v %v", args...)
	_ = fmt.Sprint([1]arrayPrinter{}, map[string]mapError{"item": {}}, struct {
		Display fieldPrinter
		Dynamic any
		hidden hiddenPrinter
	}{Dynamic: interfaceField{}, hidden: hiddenPrinter{}})
	_, _ = fmt.Sscan("word", &scanner{})
	_, _ = json.Marshal(jsonOutput{})
	_, _ = json.Marshal(textOutput{})
	_ = json.Unmarshal(nil, &jsonInput{})
	_ = json.Unmarshal(nil, &textInput{})
	_, _ = json.Marshal(&struct {
		Fields []jsonField
		Dynamic any
		Skipped skippedJSON ` + "`json:\"-\"`" + `
	}{Dynamic: interfaceJSON{}})
	_ = json.Unmarshal(nil, &map[string]jsonMapInput{})
	_ = errors.Is(fmt.Errorf("wrap: %w", errorWrapper{cause: customError{}}), onlyTarget{})
	var target *customError
	_ = errors.As(errors.Join(errorGroup{}), &target)
	_ = errors.Unwrap(errorWrapper{})
	_ = slog.Any("value", logValue{})
	_ = gob.NewEncoder(nil).Encode(gobOutput{})
	_ = gob.NewDecoder(nil).Decode(&gobInput{})
	_ = gob.NewEncoder(nil).Encode(binaryOutput{})
	_ = gob.NewDecoder(nil).Decode(&binaryInput{})
	_ = reflect.ValueOf(reflectionOnly{}).MethodByName("String")
}
func (example) Read(context.Context, resource.ReadRequest, *resource.ReadResponse) {}
func (example) Update(context.Context, resource.UpdateRequest, *resource.UpdateResponse) {}
func (example) Delete(context.Context, resource.DeleteRequest, *resource.DeleteResponse) {}
func (example) Metadata(context.Context, resource.MetadataRequest, *resource.MetadataResponse) {}
func (example) Schema(context.Context, resource.SchemaRequest, *resource.SchemaResponse) {}

type printer struct{}
func (printer) String() string { return "printed" }
type refusal struct{}
func (refusal) Error() string { return "refused" }
type formatter struct{}
func (formatter) Format(fmt.State, rune) {}
type goPrinter struct{}
func (goPrinter) GoString() string { return "printing" }
type signatureMismatch struct{}
func (signatureMismatch) String(int) string { return "not a Stringer" }
type scanner struct{}
func (*scanner) Scan(fmt.ScanState, rune) error { return nil }
type jsonOutput struct{}
func (jsonOutput) MarshalJSON() ([]byte, error) { return []byte("null"), nil }
type jsonInput struct{}
func (*jsonInput) UnmarshalJSON([]byte) error { return nil }
type textOutput struct{}
func (textOutput) MarshalText() ([]byte, error) { return []byte("text"), nil }
type textInput struct{}
func (*textInput) UnmarshalText([]byte) error { return nil }
type logValue struct{}
func (logValue) LogValue() slog.Value { return slog.StringValue("logged") }
type gobOutput struct{}
func (gobOutput) GobEncode() ([]byte, error) { return nil, nil }
type gobInput struct{}
func (*gobInput) GobDecode([]byte) error { return nil }
type binaryOutput struct{}
func (binaryOutput) MarshalBinary() ([]byte, error) { return nil, nil }
type binaryInput struct{}
func (*binaryInput) UnmarshalBinary([]byte) error { return nil }
type reflectionOnly struct{}
func (reflectionOnly) String() string { return "seen only by reflection" }
type arrayPrinter struct{}
func (arrayPrinter) String() string { return "array" }
type fieldPrinter struct{}
func (fieldPrinter) String() string { return "exported field" }
type mapError struct{}
func (mapError) Error() string { return "map value" }
type interfaceField struct{}
func (interfaceField) String() string { return "interface field" }
type hiddenPrinter struct{}
func (hiddenPrinter) String() string { return "hidden field" }
type jsonField struct{}
func (jsonField) MarshalJSON() ([]byte, error) { return nil, nil }
type jsonMapInput struct{}
func (*jsonMapInput) UnmarshalJSON([]byte) error { return nil }
type interfaceJSON struct{}
func (interfaceJSON) MarshalJSON() ([]byte, error) { return nil, nil }
type skippedJSON struct{}
func (skippedJSON) MarshalJSON() ([]byte, error) { return nil, nil }
type customError struct{}
func (customError) Error() string { return "error" }
func (customError) Is(error) bool { return false }
func (customError) As(any) bool { return false }
type errorWrapper struct{ cause error }
func (errorWrapper) Error() string { return "wrapper" }
func (w errorWrapper) Unwrap() error { return w.cause }
type errorGroup struct{}
func (errorGroup) Error() string { return "group" }
func (errorGroup) Unwrap() []error { return []error{customError{}} }
type onlyTarget struct{}
func (onlyTarget) Error() string { return "target" }
func (onlyTarget) Is(error) bool { return false }
`

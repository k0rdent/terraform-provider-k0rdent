package provider

import (
	"context"
	"encoding/json"
	"reflect"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

type privateState interface {
	GetKey(ctx context.Context, key string) ([]byte, diag.Diagnostics)
}

type privateWriter interface {
	SetKey(ctx context.Context, key string, value []byte) diag.Diagnostics
}

// privateKey is one value a resource keeps in private state, as JSON under
// name. what names it in the error for a value that can't be encoded.
type privateKey[T any] struct{ name, what string }

// get is the value held, and whether there is one. Nothing held, or something
// that doesn't decode, is the zero value.
func (k privateKey[T]) get(ctx context.Context, private privateState) (T, bool) {
	var v T
	if absent(private) {
		return v, false
	}
	raw, diags := private.GetKey(ctx, k.name)
	if diags.HasError() || len(raw) == 0 || json.Unmarshal(raw, &v) != nil {
		var zero T
		return zero, false
	}
	return v, true
}

func (k privateKey[T]) set(ctx context.Context, private privateWriter, v T) diag.Diagnostics {
	if absent(private) {
		return nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		var diags diag.Diagnostics
		// Local: the provider could not encode its own record.
		diags.AddError("Could not record "+k.what, err.Error())
		return diags
	}
	return private.SetKey(ctx, k.name, raw)
}

func (k privateKey[T]) clear(ctx context.Context, private privateWriter) diag.Diagnostics {
	if absent(private) {
		return nil
	}
	return private.SetKey(ctx, k.name, nil)
}

// absent is a private state Terraform didn't hand over. It always does; a test
// that calls a method directly may not.
func absent(private any) bool {
	v := reflect.ValueOf(private)
	return !v.IsValid() || (v.Kind() == reflect.Pointer && v.IsNil())
}

package provider

import (
	"reflect"
)

// ModifyPlan handles replacement of top-level region and project (scope.go).
type scopeRole int

const (
	notScope scopeRole = iota
	scopeReplaces
	regionInProject
)

func scopeOf(attrs reflect.Value, path string, resource bool) scopeRole {
	switch {
	case !resource || (path != nameRegion && path != nameProject):
		return notScope
	case path == nameRegion && attrs.MapIndex(reflect.ValueOf(nameProject)).IsValid():
		return regionInProject
	default:
		return scopeReplaces
	}
}

func listField(v reflect.Value, name string) []any {
	if !v.IsValid() {
		return nil
	}
	f := v.FieldByName(name)
	if !f.IsValid() {
		return nil
	}
	out := make([]any, f.Len())
	for i := range out {
		out[i] = f.Index(i).Interface()
	}
	return out
}

// RequiresReplaceIf uses its own description. RequiresReplace uses this one.
const requiresReplaceDescription = "If the value of this attribute changes, Terraform will destroy and recreate the resource."

package schemawalk

import "reflect"

// Framework maps hold struct values in interfaces. Updating a description needs a copy.
func Walk(m reflect.Value, prefix string, visit func(string, reflect.Value) reflect.Value) {
	if !m.IsValid() {
		return
	}
	for it := m.MapRange(); it.Next(); {
		v := Concrete(it.Value())
		if !v.IsValid() {
			continue
		}
		path := prefix + it.Key().String()
		if edited := visit(path, v); edited.IsValid() {
			m.SetMapIndex(it.Key(), edited)
		}
		for _, nested := range NestedMaps(v) {
			Walk(nested, path+".", visit)
		}
	}
}

func Concrete(v reflect.Value) reflect.Value {
	for v.IsValid() && (v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer) {
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return reflect.Value{}
	}
	return v
}

func NestedMaps(v reflect.Value) []reflect.Value {
	var out []reflect.Value
	for _, holder := range []reflect.Value{v, v.FieldByName("NestedObject")} {
		if !holder.IsValid() {
			continue
		}
		for _, name := range []string{"Attributes", "Blocks"} {
			if m := holder.FieldByName(name); m.IsValid() {
				out = append(out, m)
			}
		}
	}
	return out
}

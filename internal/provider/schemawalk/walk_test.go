package schemawalk_test

import (
	"reflect"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider/schemawalk"
)

func TestWalkEditsNestedSchemaAtDottedPaths(t *testing.T) {
	labels := map[string]schema.Attribute{
		"region": schema.StringAttribute{MarkdownDescription: "Region"},
		"zone":   schema.StringAttribute{MarkdownDescription: "Zone"},
		"unset":  nil,
	}
	blocks := map[string]schema.Block{
		"pool": schema.SingleNestedBlock{
			Attributes: map[string]schema.Attribute{
				"labels": schema.ListNestedAttribute{NestedObject: schema.NestedAttributeObject{Attributes: labels}},
			},
			Blocks: map[string]schema.Block{
				"timeouts": schema.SingleNestedBlock{Attributes: map[string]schema.Attribute{
					"create": schema.StringAttribute{MarkdownDescription: "Create"},
				}},
			},
		},
	}

	var paths []string
	schemawalk.Walk(reflect.ValueOf(blocks), "cluster.", func(path string, _ reflect.Value) reflect.Value {
		paths = append(paths, path)
		if path == "cluster.pool.labels.region" {
			return reflect.ValueOf(schema.StringAttribute{MarkdownDescription: "Region to provision in"})
		}
		return reflect.Value{}
	})
	wantPaths := []string{
		"cluster.pool", "cluster.pool.labels", "cluster.pool.labels.region",
		"cluster.pool.labels.zone", "cluster.pool.timeouts", "cluster.pool.timeouts.create",
	}
	slices.Sort(paths)
	if diff := cmp.Diff(wantPaths, paths); diff != "" {
		t.Errorf("visited paths (-want +got):\n%s", diff)
	}
	if got := labels["region"].GetMarkdownDescription(); got != "Region to provision in" {
		t.Errorf("region description = %q, want the visitor's replacement", got)
	}
	if got := labels["zone"].GetMarkdownDescription(); got != "Zone" {
		t.Errorf("zone description = %q, want unchanged Zone", got)
	}
}

func TestConcreteUnwrapsSchemaStructs(t *testing.T) {
	attr := schema.StringAttribute{Required: true, MarkdownDescription: "Pool name"}
	var wrapped schema.Attribute = &attr
	attrs := reflect.ValueOf(map[string]schema.Attribute{"name": wrapped, "nil": (*schema.StringAttribute)(nil)})
	for _, tc := range []struct {
		name  string
		input reflect.Value
		want  any
	}{
		{"struct", reflect.ValueOf(attr), attr},
		{"interface and pointer", attrs.MapIndex(reflect.ValueOf("name")), attr},
		{"pointer to interface", reflect.ValueOf(&wrapped), attr},
		{"absent attribute", attrs.MapIndex(reflect.ValueOf("missing")), nil},
		{"typed nil", attrs.MapIndex(reflect.ValueOf("nil")), nil},
		{"scalar", reflect.ValueOf("name"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got any
			if v := schemawalk.Concrete(tc.input); v.IsValid() {
				got = v.Interface()
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("concrete schema value (-want +got):\n%s", diff)
			}
		})
	}
}

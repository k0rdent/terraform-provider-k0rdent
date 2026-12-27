package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/hashicorp/terraform-plugin-framework/action"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/ephemeral"
	"github.com/hashicorp/terraform-plugin-framework/list"
	frameworkprovider "github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

var recordRegisteredSchemas = flag.Bool("update-registered-schemas", false, "record the registered schema snapshot if it does not exist")

func TestRegisteredSchemaSnapshot(t *testing.T) {
	const golden = "testdata/registered-schemas.json"
	got, err := json.MarshalIndent(snapshotRegisteredSchemas(context.Background(), t), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if *recordRegisteredSchemas {
		f, openErr := os.OpenFile(golden, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if openErr != nil {
			t.Fatal(openErr)
		}
		_, writeErr := f.Write(got)
		closeErr := f.Close()
		if writeErr != nil || closeErr != nil {
			t.Fatalf("record schema snapshot: write: %v, close: %v", writeErr, closeErr)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(want, got) {
		t.Errorf("registered schemas changed (-golden +current):\n%s", cmp.Diff(strings.Split(string(want), "\n"), strings.Split(string(got), "\n")))
	}
}

func snapshotRegisteredSchemas(ctx context.Context, t *testing.T) map[string]any {
	t.Helper()
	snapshot := func(name string, schema any, diagnostics diag.Diagnostics) map[string]any {
		t.Helper()
		if diagnostics.HasError() {
			t.Fatalf("%s: schema: %v", name, diagnostics)
		}
		return snapshotSchemaNode(ctx, t, reflect.ValueOf(schema))
	}

	p := New("test")()
	var providerSchema frameworkprovider.SchemaResponse
	p.Schema(ctx, frameworkprovider.SchemaRequest{}, &providerSchema)

	resources := map[string]any{}
	identities := map[string]any{}
	for _, r := range registeredResources(t) {
		resources[r.typeName] = snapshotSchemaNode(ctx, t, reflect.ValueOf(r.schema))
		identity := identitySchemaOf(t, r.resource).IdentitySchema
		identities[r.typeName] = snapshotSchemaNode(ctx, t, reflect.ValueOf(identity))
	}

	dataSources := map[string]any{}
	for _, factory := range p.DataSources(ctx) {
		d := factory()
		var md datasource.MetadataResponse
		d.Metadata(ctx, datasource.MetadataRequest{ProviderTypeName: ProviderTypeName}, &md)
		var sr datasource.SchemaResponse
		d.Schema(ctx, datasource.SchemaRequest{}, &sr)
		dataSources[md.TypeName] = snapshot(md.TypeName, sr.Schema, sr.Diagnostics)
	}

	ephemeralResources := map[string]any{}
	for _, factory := range p.EphemeralResources(ctx) {
		e := factory()
		var md ephemeral.MetadataResponse
		e.Metadata(ctx, ephemeral.MetadataRequest{ProviderTypeName: ProviderTypeName}, &md)
		var sr ephemeral.SchemaResponse
		e.Schema(ctx, ephemeral.SchemaRequest{}, &sr)
		ephemeralResources[md.TypeName] = snapshot(md.TypeName, sr.Schema, sr.Diagnostics)
	}

	actions := map[string]any{}
	for _, factory := range p.Actions(ctx) {
		a := factory()
		var md action.MetadataResponse
		a.Metadata(ctx, action.MetadataRequest{ProviderTypeName: ProviderTypeName}, &md)
		var sr action.SchemaResponse
		a.Schema(ctx, action.SchemaRequest{}, &sr)
		actions[md.TypeName] = snapshot(md.TypeName, sr.Schema, sr.Diagnostics)
	}

	listResources := map[string]any{}
	for _, factory := range p.ListResources(ctx) {
		l := factory()
		var md resource.MetadataResponse
		l.Metadata(ctx, resource.MetadataRequest{ProviderTypeName: ProviderTypeName}, &md)
		var sr list.ListResourceSchemaResponse
		l.ListResourceConfigSchema(ctx, list.ListResourceSchemaRequest{}, &sr)
		listResources[md.TypeName] = snapshot(md.TypeName, sr.Schema, sr.Diagnostics)
	}

	return map[string]any{
		"provider":            snapshot(ProviderTypeName, providerSchema.Schema, providerSchema.Diagnostics),
		"resources":           resources,
		"resource_identities": identities,
		"data_sources":        dataSources,
		"ephemeral_resources": ephemeralResources,
		"actions":             actions,
		"list_resources":      listResources,
	}
}

// Walk the returned framework structs so the snapshot includes nested objects
// and blocks, and keeps zero-valued flags and exact description text.
func snapshotSchemaNode(ctx context.Context, t *testing.T, v reflect.Value) map[string]any {
	t.Helper()
	v, ok := concreteSchemaValue(v)
	if !ok {
		t.Fatalf("expected a schema struct, got %v", v)
	}
	node := map[string]any{"Kind": v.Type().Name()}
	switch s := v.Interface().(type) {
	case interface{ GetType() attr.Type }:
		node["Type"] = s.GetType().String()
	case interface{ Type() attr.Type }:
		node["Type"] = s.Type().String()
	}
	for i := range v.NumField() {
		name, field := v.Type().Field(i).Name, v.Field(i)
		switch name {
		case "Attributes", "Blocks":
			node[name] = snapshotSchemaChildren(ctx, t, field)
		case "NestedObject":
			node[name] = snapshotSchemaNode(ctx, t, field)
		case "Validators", "PlanModifiers":
			node[name] = snapshotRuleDescriptions(ctx, t, field)
		case "CustomType", "ElementType", "AttributeTypes":
			// These fields feed the effective type reported above.
		case "Default":
			if !field.IsNil() {
				node[name] = snapshotSchemaDefault(ctx, t, v)
			}
		default:
			switch field.Kind() {
			case reflect.Bool, reflect.Int64, reflect.String:
				node[name] = field.Interface()
			default:
				t.Fatalf("cannot snapshot %v.%s", v.Type(), name)
			}
		}
	}
	return node
}

func snapshotSchemaDefault(ctx context.Context, t *testing.T, v reflect.Value) string {
	t.Helper()
	value, ok := defaultValue(ctx, v)
	if !ok {
		t.Fatalf("cannot snapshot the default for %v", v.Type())
	}
	return value
}

func snapshotSchemaChildren(ctx context.Context, t *testing.T, field reflect.Value) map[string]any {
	t.Helper()
	children := map[string]any{}
	entries := field.MapRange()
	for entries.Next() {
		children[entries.Key().String()] = snapshotSchemaNode(ctx, t, entries.Value())
	}
	return children
}

func snapshotRuleDescriptions(ctx context.Context, t *testing.T, field reflect.Value) []map[string]string {
	t.Helper()
	descriptions := make([]map[string]string, 0, field.Len())
	for i := range field.Len() {
		rule := field.Index(i).Interface()
		d, ok := rule.(interface {
			Description(context.Context) string
			MarkdownDescription(context.Context) string
		})
		if !ok {
			t.Fatalf("schema rule %d (%T) does not provide descriptions", i, rule)
		}
		descriptions = append(descriptions, map[string]string{
			"Description": d.Description(ctx), "MarkdownDescription": d.MarkdownDescription(ctx),
		})
	}
	return descriptions
}

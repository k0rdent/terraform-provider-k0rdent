package provider

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/action"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/ephemeral"
	"github.com/hashicorp/terraform-plugin-framework/list"
	fwprovider "github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

type SchemaSurface int

const (
	PersistedSurface SchemaSurface = iota
	EphemeralSurface
)

func CredentialViolations(surface SchemaSurface, schema any) []string {
	var out []string
	walkSchemaAttributes(reflect.ValueOf(schema), "", func(path string, a attributeFlags) {
		name := path[strings.LastIndex(path, ".")+1:]
		credential := LooksLikeCredential(name)
		switch {
		case surface == PersistedSurface && a.writeOnly && !a.computed:
			// Write-only inputs stay out of state and saved plans. See ADR 7.
		case surface == PersistedSurface && (path == tokenDigestAttribute || a.ownershipDigest && !a.sensitive) && a.computed && !a.configurable:
			// The attribute stores a SHA-256 digest of the create token. The
			// platform can return the token in a tag.
		case surface == PersistedSurface && credential:
			out = append(out, fmt.Sprintf("%s is named like a credential, and this surface is written to state or a plan", path))
		case surface == PersistedSurface && a.sensitive && !a.field:
			out = append(out, fmt.Sprintf("%s is marked Sensitive, which says it carries a secret, and this surface is written to state or a plan", path))
		case surface == EphemeralSurface && credential && a.configurable:
			out = append(out, fmt.Sprintf("%s is named like a credential and a configuration can set it", path))
		case surface == EphemeralSurface && credential && !a.sensitive:
			out = append(out, fmt.Sprintf("%s is named like a credential and isn't marked Sensitive", path))
		}
	})
	slices.Sort(out)
	return out
}

type attributeFlags struct {
	sensitive, configurable, computed, field, writeOnly, ownershipDigest bool
}

func walkSchemaAttributes(v reflect.Value, prefix string, fn func(path string, a attributeFlags)) {
	for _, method := range []string{"GetAttributes", "GetBlocks"} {
		get := v.MethodByName(method)
		if !get.IsValid() {
			continue
		}
		children := get.Call(nil)[0]
		keys := children.MapKeys()
		slices.SortFunc(keys, func(a, b reflect.Value) int { return strings.Compare(a.String(), b.String()) })
		for _, k := range keys {
			child := children.MapIndex(k).Elem()
			path := prefix + k.String()
			visitSchemaAttribute(child, path, fn)
			if nested := child.MethodByName("GetNestedObject"); nested.IsValid() {
				walkSchemaAttributes(nested.Call(nil)[0], path+".", fn)
			}
		}
	}
}

func visitSchemaAttribute(child reflect.Value, path string, fn func(path string, a attributeFlags)) {
	a, ok := child.Interface().(interface {
		IsSensitive() bool
		IsOptional() bool
		IsRequired() bool
		IsComputed() bool
		GetType() attr.Type
	})
	if !ok {
		return
	}
	_, digest := a.GetType().(ownershipDigestType)
	flags := attributeFlags{
		ownershipDigest: digest,
		sensitive:       a.IsSensitive(), configurable: a.IsOptional() || a.IsRequired(), computed: a.IsComputed(),
	}
	if wo, ok := child.Interface().(interface{ IsWriteOnly() bool }); ok {
		flags.writeOnly = wo.IsWriteOnly()
	}
	fn(path, flags)
	if !child.MethodByName("GetNestedObject").IsValid() {
		// Nested schema attributes are checked below with their own flags.
		flags.field = true
		walkTypeFields(a.GetType(), path+".", flags, fn)
	}
}

func walkTypeFields(typ attr.Type, prefix string, flags attributeFlags, fn func(path string, a attributeFlags)) {
	switch t := typ.(type) {
	case attr.TypeWithAttributeTypes:
		fields := t.AttributeTypes()
		names := make([]string, 0, len(fields))
		for name := range fields {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			fn(prefix+name, flags)
			walkTypeFields(fields[name], prefix+name+".", flags, fn)
		}
	case attr.TypeWithElementType:
		walkTypeFields(t.ElementType(), prefix, flags, fn)
	case attr.TypeWithElementTypes:
		for _, elem := range t.ElementTypes() {
			walkTypeFields(elem, prefix, flags, fn)
		}
	}
}

func SchemaCredentialFindings(ctx context.Context) (findings []string, surfaces int) {
	return schemaCredentialFindings(ctx, New("credential-gate")())
}

func schemaCredentialFindings(ctx context.Context, p fwprovider.Provider) (findings []string, surfaces int) {
	add := func(kind, name string, violations []string) {
		surfaces++
		for _, v := range violations {
			findings = append(findings, fmt.Sprintf("%s %s: %s", kind, name, v))
		}
	}

	var ps fwprovider.SchemaResponse
	p.Schema(ctx, fwprovider.SchemaRequest{}, &ps)
	add("provider", ProviderTypeName, CredentialViolations(PersistedSurface, ps.Schema))

	for _, newResource := range p.Resources(ctx) {
		r := newResource()
		var md resource.MetadataResponse
		r.Metadata(ctx, resource.MetadataRequest{ProviderTypeName: ProviderTypeName}, &md)
		var s resource.SchemaResponse
		r.Schema(ctx, resource.SchemaRequest{}, &s)
		add("resource", md.TypeName, CredentialViolations(PersistedSurface, s.Schema))
	}
	for _, newDataSource := range p.DataSources(ctx) {
		d := newDataSource()
		var md datasource.MetadataResponse
		d.Metadata(ctx, datasource.MetadataRequest{ProviderTypeName: ProviderTypeName}, &md)
		var s datasource.SchemaResponse
		d.Schema(ctx, datasource.SchemaRequest{}, &s)
		add("data source", md.TypeName, CredentialViolations(PersistedSurface, s.Schema))
	}
	if ep, ok := p.(fwprovider.ProviderWithEphemeralResources); ok {
		for _, newEphemeral := range ep.EphemeralResources(ctx) {
			e := newEphemeral()
			var md ephemeral.MetadataResponse
			e.Metadata(ctx, ephemeral.MetadataRequest{ProviderTypeName: ProviderTypeName}, &md)
			var s ephemeral.SchemaResponse
			e.Schema(ctx, ephemeral.SchemaRequest{}, &s)
			add("ephemeral resource", md.TypeName, CredentialViolations(EphemeralSurface, s.Schema))
		}
	}
	if lp, ok := p.(fwprovider.ProviderWithListResources); ok {
		for _, newList := range lp.ListResources(ctx) {
			l := newList()
			var md resource.MetadataResponse
			l.Metadata(ctx, resource.MetadataRequest{ProviderTypeName: ProviderTypeName}, &md)
			var s list.ListResourceSchemaResponse
			l.ListResourceConfigSchema(ctx, list.ListResourceSchemaRequest{}, &s)
			add("list resource", md.TypeName, ListResourceCredentialViolations(md.TypeName, s.Schema))
		}
	}
	if ap, ok := p.(fwprovider.ProviderWithActions); ok {
		for _, newAction := range ap.Actions(ctx) {
			a := newAction()
			var md action.MetadataResponse
			a.Metadata(ctx, action.MetadataRequest{ProviderTypeName: ProviderTypeName}, &md)
			var s action.SchemaResponse
			a.Schema(ctx, action.SchemaRequest{}, &s)
			add(nameAction, md.TypeName, CredentialViolations(PersistedSurface, s.Schema))
		}
	}
	return findings, surfaces
}

// The cluster's create_token filter records provenance. See ADR 7.
func ListResourceCredentialViolations(typeName string, schema any) []string {
	violations := CredentialViolations(PersistedSurface, schema)
	if typeName != ResourceName(clusterResourceSuffix) {
		return violations
	}
	return slices.DeleteFunc(violations, func(v string) bool {
		return v == "create_token is named like a credential, and this surface is written to state or a plan"
	})
}

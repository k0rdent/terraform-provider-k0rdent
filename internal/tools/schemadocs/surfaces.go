package schemadocs

import (
	"context"
	"reflect"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/action"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/ephemeral"
	"github.com/hashicorp/terraform-plugin-framework/list"
	fwprovider "github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

type Surface struct {
	Importable                                 bool
	Kind, Name, Page, Description, Deprecation string
	Attributes, Blocks                         reflect.Value
}

const actionKind = "action"

var pageDirs = map[string]string{
	"resource":           "resources",
	"data source":        "data-sources",
	"ephemeral resource": "ephemeral-resources",
	"list resource":      "list-resources",
	actionKind:           "actions",
}

func schemaSurface(providerName, kind, name, doc, deprecation string, attributes, blocks any) Surface {
	s := Surface{Kind: kind, Name: name, Description: doc, Deprecation: deprecation,
		Attributes: reflect.ValueOf(attributes), Blocks: reflect.ValueOf(blocks)}
	if dir := pageDirs[kind]; dir != "" {
		s.Page = dir + "/" + strings.TrimPrefix(name, providerName+"_")
	}
	return s
}

type Provider interface {
	fwprovider.Provider
	fwprovider.ProviderWithEphemeralResources
	listAndActionProvider
}

type listAndActionProvider interface {
	ListResources(context.Context) []func() list.ListResource
	Actions(context.Context) []func() action.Action
}

func Surfaces(ctx context.Context, p Provider) []Surface {
	var meta fwprovider.MetadataResponse
	p.Metadata(ctx, fwprovider.MetadataRequest{}, &meta)
	providerName := meta.TypeName
	var ps fwprovider.SchemaResponse
	p.Schema(ctx, fwprovider.SchemaRequest{}, &ps)
	s := ps.Schema
	out := []Surface{schemaSurface(providerName, "provider", providerName, s.MarkdownDescription, s.DeprecationMessage, s.Attributes, s.Blocks)}
	mdReq := resource.MetadataRequest{ProviderTypeName: providerName}
	for _, newResource := range p.Resources(ctx) {
		r := newResource()
		var md resource.MetadataResponse
		var sr resource.SchemaResponse
		r.Metadata(ctx, mdReq, &md)
		r.Schema(ctx, resource.SchemaRequest{}, &sr)
		s := sr.Schema
		doc := schemaSurface(providerName, "resource", md.TypeName, s.MarkdownDescription, s.DeprecationMessage, s.Attributes, s.Blocks)
		_, doc.Importable = r.(resource.ResourceWithImportState)
		out = append(out, doc)
	}
	for _, newDataSource := range p.DataSources(ctx) {
		d := newDataSource()
		var md datasource.MetadataResponse
		var sr datasource.SchemaResponse
		d.Metadata(ctx, datasource.MetadataRequest{ProviderTypeName: providerName}, &md)
		d.Schema(ctx, datasource.SchemaRequest{}, &sr)
		s := sr.Schema
		out = append(out, schemaSurface(providerName, "data source", md.TypeName, s.MarkdownDescription, s.DeprecationMessage, s.Attributes, s.Blocks))
	}
	for _, newEphemeral := range p.EphemeralResources(ctx) {
		e := newEphemeral()
		var md ephemeral.MetadataResponse
		var sr ephemeral.SchemaResponse
		e.Metadata(ctx, ephemeral.MetadataRequest{ProviderTypeName: providerName}, &md)
		e.Schema(ctx, ephemeral.SchemaRequest{}, &sr)
		s := sr.Schema
		out = append(out, schemaSurface(providerName, "ephemeral resource", md.TypeName, s.MarkdownDescription, s.DeprecationMessage, s.Attributes, s.Blocks))
	}
	return append(out, ListAndActionSurfaces(ctx, p, providerName)...)
}

func ListAndActionSurfaces(ctx context.Context, p listAndActionProvider, providerName string) []Surface {
	var out []Surface
	mdReq := resource.MetadataRequest{ProviderTypeName: providerName}
	for _, newList := range p.ListResources(ctx) {
		l := newList()
		var md resource.MetadataResponse
		var sr list.ListResourceSchemaResponse
		l.Metadata(ctx, mdReq, &md)
		l.ListResourceConfigSchema(ctx, list.ListResourceSchemaRequest{}, &sr)
		s := sr.Schema
		out = append(out, schemaSurface(providerName, "list resource", md.TypeName, s.MarkdownDescription, s.DeprecationMessage, s.Attributes, s.Blocks))
	}
	for _, newAction := range p.Actions(ctx) {
		a := newAction()
		var md action.MetadataResponse
		var sr action.SchemaResponse
		a.Metadata(ctx, action.MetadataRequest{ProviderTypeName: providerName}, &md)
		a.Schema(ctx, action.SchemaRequest{}, &sr)
		s := sr.Schema
		out = append(out, schemaSurface(providerName, actionKind, md.TypeName, s.MarkdownDescription, s.DeprecationMessage, s.Attributes, s.Blocks))
	}
	return out
}

func RegisteredPages(ctx context.Context, p Provider) map[string]Surface {
	pages := map[string]Surface{}
	for _, s := range Surfaces(ctx, p) {
		if s.Page != "" {
			pages[s.Page] = s
		}
	}
	return pages
}

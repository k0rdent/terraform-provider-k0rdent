package schemadocs_test

import (
	"context"
	"encoding/csv"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/google/go-cmp/cmp"
	fwprovider "github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider/schemaprose"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/tools/schemadocs"
)

const (
	clusterResource = "resources/kubernetes_cluster"
	clusterData     = "data-sources/kubernetes_cluster"
	clustersData    = "data-sources/kubernetes_clusters"
	clusterList     = "list-resources/kubernetes_cluster"
	clusterCancel   = "actions/cluster_cancel_operation"
	clusterConfig   = "ephemeral-resources/cluster_kubeconfig"
)

func TestPageSectionsRendersRegisteredSchemas(t *testing.T) {
	const template = `
{{.Kind}} {{.Name}} {{.BlockType}} importable={{.Importable}}
{{- if .Timeouts}}
{{range .Timeouts}}{{.Name}}={{.Default}} {{.Description}}
{{end}}hardware={{.Hardware}} create={{.CanCreate}}
{{- end}}
{{- range .Links}}
{{.Page}} {{.Kind}} {{.Name}} {{.Why}}
{{- end}}`
	fsys := pageFiles(template, clusterResource+"\t"+clusterCancel+"\tcancel an in-flight operation\n")
	got, err := schemadocs.PageSections(t.Context(), provider.New("docs")(), fsys, timeoutDefaults())
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ page, want string }{
		{clusterResource, `resource k0rdent_kubernetes_cluster resource importable=true
create=3h Bounds the whole create, including the wait until the platform reports it ready.
update=6h30m Bounds the whole update, including the wait until the platform settles.
delete=3h Bounds the whole destroy, including the wait until the platform reports it gone.
hardware=true create=true
data-sources/kubernetes_cluster data source k0rdent_kubernetes_cluster read-existing
list-resources/kubernetes_cluster list resource k0rdent_kubernetes_cluster query
actions/cluster_cancel_operation action k0rdent_cluster_cancel_operation cancel an in-flight operation`},
		{clusterList, `list resource k0rdent_kubernetes_cluster resource importable=false
resources/kubernetes_cluster resource k0rdent_kubernetes_cluster adopt-type`},
		{clusterCancel, `action k0rdent_cluster_cancel_operation action importable=false
invoke=2h Bounds the whole invocation, including any wait until the platform settles.
hardware=false create=false`},
		{clusterConfig, `ephemeral resource k0rdent_cluster_kubeconfig ephemeral importable=false
open=2h Bounds opening it, including the wait while the cluster is creating or updating.
hardware=false create=false`},
	} {
		t.Run(tc.page, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, got[tc.page]); diff != "" {
				t.Errorf("rendered section (-want +got):\n%s", diff)
			}
		})
	}
	if _, ok := got[""]; ok {
		t.Error("supplemental sections should exclude the provider schema")
	}
}

func TestPageSectionsRejectsInvalidInputs(t *testing.T) {
	const missingPage = "resources/removed"
	for _, tc := range []struct {
		name string
		fsys fs.FS
		want string
		err  error
	}{
		{"invalid template", pageFiles("{{end}}", ""), "unexpected {{end}}", nil},
		{"missing related links", fstest.MapFS{"page.md.tmpl": {Data: []byte("page")}}, "related.tsv", fs.ErrNotExist},
		{"incomplete TSV row", pageFiles("page", clusterResource+"\t"+clusterData+"\n"), "related.tsv", csv.ErrFieldCount},
		{"unknown source", pageFiles("page", missingPage+"\t"+clusterData+"\tread\n"),
			"related.tsv lists unregistered page " + missingPage, nil},
		{"unknown target", pageFiles("page", clusterResource+"\t"+missingPage+"\tread\n"),
			clusterResource + " links to unregistered page " + missingPage, nil},
		{"invalid template field", pageFiles("{{.MissingField}}", ""),
			"can't evaluate field MissingField", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := schemadocs.PageSections(t.Context(), provider.New("docs")(), tc.fsys, timeoutDefaults())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("PageSections error = %v, want %q", err, tc.want)
			}
			if tc.err != nil && !errors.Is(err, tc.err) {
				t.Errorf("PageSections error = %v, want it to wrap %v", err, tc.err)
			}
			if got != nil {
				t.Errorf("PageSections returned %d partial sections on error", len(got))
			}
		})
	}
}

func pageFiles(template, links string) fstest.MapFS {
	return fstest.MapFS{
		"page.md.tmpl": {Data: []byte(template)},
		"related.tsv":  {Data: []byte(links)},
	}
}

func timeoutDefaults() schemaprose.Timeouts {
	return schemaprose.Timeouts{Default: "2h", LongDefault: "3h", ClusterUpdateDefault: "6h30m", Env: "K0RDENT_OPERATION_TIMEOUT"}
}

func TestRelatedLinksExplainsClusterRecoveryAndAdoption(t *testing.T) {
	registered := map[string]schemadocs.Surface{
		clusterResource: {}, clusterData: {}, clustersData: {}, clusterConfig: {},
	}
	for _, tc := range []struct {
		page  string
		extra []schemadocs.RelatedLink
		want  []schemadocs.RelatedLink
	}{
		{clusterResource, []schemadocs.RelatedLink{
			{Page: clusterResource, Why: "self"},
			{Page: clusterData, Why: "override"},
			{Page: clusterConfig, Why: "fetch a kubeconfig"},
			{Page: clusterConfig, Why: "duplicate"},
		}, []schemadocs.RelatedLink{
			{Page: clusterData, Why: "read-existing"},
			{Page: clusterConfig, Why: "fetch a kubeconfig"},
		}},
		{clusterData, nil, []schemadocs.RelatedLink{
			{Page: clusterResource, Why: "manage"},
			{Page: clustersData, Why: "recovery"},
		}},
		{clustersData, nil, []schemadocs.RelatedLink{
			{Page: clusterData, Why: "read-id"},
			{Page: clusterResource, Why: "adopt-only"},
		}},
	} {
		t.Run(tc.page, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, schemadocs.RelatedLinks(tc.page, registered, tc.extra)); diff != "" {
				t.Errorf("related links (-want +got):\n%s", diff)
			}
		})
	}
}

type deprecatedProvider struct{ schemadocs.Provider }

func (deprecatedProvider) Schema(_ context.Context, _ fwprovider.SchemaRequest, resp *fwprovider.SchemaResponse) {
	resp.Schema = schema.Schema{
		DeprecationMessage: "Use the new provider. REMOVED IN V3.0.0.",
		Blocks: map[string]schema.Block{
			"auth": schema.SingleNestedBlock{Attributes: map[string]schema.Attribute{
				"token":   schema.StringAttribute{Optional: true, DeprecationMessage: "Use a credential file instead."},
				"profile": schema.StringAttribute{Optional: true},
			}},
		},
	}
}

func TestSchemaDeprecationsNamesPagesPathsAndRemovalVersions(t *testing.T) {
	p := deprecatedProvider{Provider: provider.New("docs")()}
	var got []schemadocs.SchemaDeprecation
	for _, d := range schemadocs.SchemaDeprecations(t.Context(), p) {
		if d.Surface == "provider" || d.Surface == "data-source/k0rdent_cluster_kubeconfig" {
			got = append(got, d)
		}
	}
	want := []schemadocs.SchemaDeprecation{
		{Surface: "data-source/k0rdent_cluster_kubeconfig", Page: "data-sources/cluster_kubeconfig.md", RemovalVersion: "v1.0.0"},
		{Surface: "provider", Page: "index.md", RemovalVersion: "v3.0.0"},
		{Surface: "provider", Path: "auth.token", Page: "index.md"},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("schema deprecations (-want +got):\n%s", diff)
	}
}

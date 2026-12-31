package schemadocs

import (
	"context"
	"encoding/csv"
	"fmt"
	"io/fs"
	"reflect"
	"strings"
	"text/template"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider/schemaprose"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider/schemawalk"
)

type RelatedLink struct {
	Page, Why string
}

// ReadRelatedPages reads additional links beyond the schema-derived counterparts.
func ReadRelatedPages(fsys fs.FS) (map[string][]RelatedLink, error) {
	file, err := fsys.Open("related.tsv")
	if err != nil {
		return nil, err
	}
	defer file.Close()
	r := csv.NewReader(file)
	r.Comma = '\t'
	r.FieldsPerRecord = 3
	rows, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("related.tsv: %w", err)
	}
	pages := make(map[string][]RelatedLink)
	for _, row := range rows {
		pages[row[0]] = append(pages[row[0]], RelatedLink{Page: row[1], Why: row[2]})
	}
	return pages, nil
}

// Registry page directories, as related links name them.
const (
	resourcesDir     = "resources/"
	dataSourcesDir   = "data-sources/"
	listResourcesDir = "list-resources/"
)

func RelatedLinks(page string, registered map[string]Surface, extra []RelatedLink) []RelatedLink {
	dir, short, _ := strings.Cut(page, "/")
	var links []RelatedLink
	seen := map[string]bool{page: true}
	link := func(path, why string) {
		if _, ok := registered[path]; ok && !seen[path] {
			seen[path] = true
			links = append(links, RelatedLink{path, why})
		}
	}
	switch dir {
	case "resources":
		link(dataSourcesDir+short, "read-existing")
		link(listResourcesDir+short, "query")
	case "list-resources":
		link(resourcesDir+short, "adopt-type")
	case "data-sources":
		link(resourcesDir+short, "manage")
		reason := "list"
		if short == "kubernetes_cluster" {
			reason = "recovery"
		}
		link(dataSourcesDir+short+"s", reason)
		if singular, ok := strings.CutSuffix(short, "s"); ok {
			link(dataSourcesDir+singular, "read-id")
			if singular == "kubernetes_cluster" {
				link(resourcesDir+singular, "adopt-only")
			}
		}
	}
	for _, l := range extra {
		if !seen[l.Page] {
			seen[l.Page] = true
			links = append(links, l)
		}
	}
	return links
}

type timeout struct {
	Name, Default, Description string
}

type pageLink struct {
	Name, Kind string
	RelatedLink
}

type pageData struct {
	Surface
	Defaults            schemaprose.Timeouts
	AddressPool         string
	Timeouts            []timeout
	Links               []pageLink
	Hardware, CanCreate bool
	BlockType, Indent   string
	Width               int
}

var timeoutOrder = [...]string{"create", "read", "update", "delete", "open", "invoke"}

func (d *pageData) collectTimeouts() error {
	if !d.Blocks.IsValid() {
		return nil
	}
	block := schemawalk.Concrete(d.Blocks.MapIndex(reflect.ValueOf("timeouts")))
	if !block.IsValid() {
		return nil
	}
	attrs := block.FieldByName("Attributes")
	longDefault, err := schemaprose.Render("timeout-long-default", d.Defaults)
	if err != nil {
		return err
	}
	clusterUpdateDefault, err := schemaprose.Render("timeout-cluster-update-default", d.Defaults)
	if err != nil {
		return err
	}
	regularDefault, err := schemaprose.Render("timeout-default", d.Defaults)
	if err != nil {
		return err
	}
	for _, name := range timeoutOrder {
		attr := schemawalk.Concrete(attrs.MapIndex(reflect.ValueOf(name)))
		if !attr.IsValid() {
			continue
		}
		markdown := attr.FieldByName("MarkdownDescription").String()
		description, _, _ := strings.Cut(markdown, " "+regularDefault)
		def := d.Defaults.Default
		if before, _, long := strings.Cut(markdown, " "+longDefault); long {
			d.Hardware = true
			def = d.Defaults.LongDefault
			description = before
		} else if before, _, update := strings.Cut(markdown, " "+clusterUpdateDefault); update {
			def = d.Defaults.ClusterUpdateDefault
			description = before
		}
		d.CanCreate = d.CanCreate || name == "create"
		d.Width = max(d.Width, len(name))
		d.Timeouts = append(d.Timeouts, timeout{name, def, description})
	}
	return nil
}

// PageSections renders the supplemental template for each registered page.
func PageSections(ctx context.Context, p Provider, fsys fs.FS, defaults schemaprose.Timeouts) (map[string]string, error) {
	tmpl, err := template.ParseFS(fsys, "page.md.tmpl")
	if err != nil {
		return nil, err
	}
	extra, err := ReadRelatedPages(fsys)
	if err != nil {
		return nil, err
	}
	registered := RegisteredPages(ctx, p)
	for page, links := range extra {
		if _, ok := registered[page]; !ok {
			return nil, fmt.Errorf("related.tsv lists unregistered page %s", page)
		}
		for _, link := range links {
			if _, ok := registered[link.Page]; !ok {
				return nil, fmt.Errorf("%s links to unregistered page %s", page, link.Page)
			}
		}
	}
	pool := strings.Replace(k0rdent.Operations["listAddressPools"].Path, "{region}", "us-texas-1", 1) + "/tenant"
	out := make(map[string]string, len(registered))
	for page, s := range registered {
		data := pageData{Surface: s, Defaults: defaults, AddressPool: pool, BlockType: "resource", Indent: "  "}
		switch s.Kind {
		case "ephemeral resource":
			data.BlockType = "ephemeral"
		case actionKind:
			data.BlockType, data.Indent = actionKind, "    "
		}
		if err := data.collectTimeouts(); err != nil {
			return nil, fmt.Errorf("%s: %w", page, err)
		}
		for _, l := range RelatedLinks(page, registered, extra[page]) {
			target := registered[l.Page]
			data.Links = append(data.Links, pageLink{Name: target.Name, Kind: target.Kind, RelatedLink: l})
		}
		var b strings.Builder
		if err := tmpl.Execute(&b, data); err != nil {
			return nil, fmt.Errorf("%s: %w", page, err)
		}
		out[page] = strings.TrimLeft(b.String(), "\n")
	}
	return out, nil
}

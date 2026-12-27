package schemadocs

import (
	"context"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider/schemawalk"
)

// RemovalVersion is the part of a message that names the release the
// deprecated thing goes in: "removed in v1.0.0". The major is captured.
var RemovalVersion = regexp.MustCompile(`(?i)\bremoved in v([0-9]+)\.0\.0\b`)

// SchemaDeprecation identifies a deprecated schema element and its Registry page.
type SchemaDeprecation struct {
	Surface, Path, Page, RemovalVersion string
}

// SchemaDeprecations lists the deprecated elements of every registered schema.
func SchemaDeprecations(ctx context.Context, p Provider) []SchemaDeprecation {
	var out []SchemaDeprecation
	for _, s := range Surfaces(ctx, p) {
		surface, page := "provider", "index.md"
		if s.Page != "" {
			surface = strings.ReplaceAll(s.Kind, " ", "-") + "/" + s.Name
			page = s.Page + ".md"
		}
		VisitSchemaDeprecations(s, func(path, message string) {
			var version string
			if m := RemovalVersion.FindStringSubmatch(message); m != nil {
				version = "v" + m[1] + ".0.0"
			}
			out = append(out, SchemaDeprecation{Surface: surface, Path: path, Page: page, RemovalVersion: version})
		})
	}
	slices.SortFunc(out, func(a, b SchemaDeprecation) int { return strings.Compare(a.Surface+"."+a.Path, b.Surface+"."+b.Path) })
	return out
}

func VisitSchemaDeprecations(s Surface, visit func(path, message string)) {
	if s.Deprecation != "" {
		visit("", s.Deprecation)
	}
	for _, m := range []reflect.Value{s.Attributes, s.Blocks} {
		schemawalk.Walk(m, "", func(path string, v reflect.Value) reflect.Value {
			if d, ok := v.Interface().(interface{ GetDeprecationMessage() string }); ok {
				if message := d.GetDeprecationMessage(); message != "" {
					visit(path, message)
				}
			}
			return reflect.Value{}
		})
	}
}

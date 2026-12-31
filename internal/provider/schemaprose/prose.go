// Package schemaprose renders the Markdown descriptions exposed by the provider schema.
package schemaprose

import (
	_ "embed"
	"fmt"
	"strings"
	"text/template"
	"time"
)

//go:embed templates/descriptions.md.tmpl
var descriptions string

var prose, parseErr = template.New("descriptions").Parse(descriptions)

// Render executes a named schema description template.
func Render(name string, data any) (string, error) {
	if parseErr != nil {
		return "", fmt.Errorf("parse schema descriptions: %w", parseErr)
	}
	var b strings.Builder
	if err := prose.ExecuteTemplate(&b, name, data); err != nil {
		return "", fmt.Errorf("render schema description %q: %w", name, err)
	}
	return b.String(), nil
}

// ShortDuration omits zero minutes and seconds at the end of hour and minute values.
func ShortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// Timeouts supplies the defaults advertised in schema descriptions and on Registry pages.
type Timeouts struct {
	Default, LongDefault, ClusterUpdateDefault, CreateOverrun, Env string
	Hardware, Cluster                                              bool
}

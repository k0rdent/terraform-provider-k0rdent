// Command docsections inserts Timeouts and Related, which tfplugindocs can't render.
package main

import (
	"context"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider/schemaprose"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/tools/schemadocs"
)

func main() {
	dir := flag.String("docs", "docs", "the generated documentation directory")
	flag.Parse()
	if err := run(*dir); err != nil {
		fmt.Fprintln(os.Stderr, "docsections:", err)
		os.Exit(1)
	}
}

func run(dir string) error {
	sections, err := schemadocs.PageSections(context.Background(), provider.New("docs")(), os.DirFS("templates/_partials"), schemaprose.Timeouts{
		Default:     schemaprose.ShortDuration(provider.DefaultOperationTimeout),
		LongDefault: schemaprose.ShortDuration(provider.DefaultLongOperationTimeout),
		Env:         provider.EnvVar("OPERATION_TIMEOUT"),
	})
	if err != nil {
		return err
	}
	for _, page := range slices.Sorted(maps.Keys(sections)) {
		path := filepath.Join(dir, filepath.FromSlash(page)+".md")
		raw, err := os.ReadFile(path) //nolint:gosec // a page this repository generates
		if err != nil {
			return fmt.Errorf("%s has no generated page: %w", page, err)
		}
		out, err := insert(string(raw), sections[page])
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if err := os.WriteFile(path, []byte(out), 0o644); err != nil { //nolint:gosec // documentation, read by everyone
			return err
		}
	}
	return nil
}

func insert(page, sections string) (string, error) {
	if strings.TrimSpace(sections) == "" {
		return page, nil
	}
	for _, line := range strings.Split(sections, "\n") {
		if strings.HasPrefix(line, "## ") && strings.Contains(page, "\n"+line+"\n") {
			return "", fmt.Errorf("already has %q: run the generator first", line)
		}
	}
	const importHeading = "\n## Import\n"
	before, after, hasImport := strings.Cut(page, importHeading)
	out := strings.TrimRight(before, "\n") + "\n\n" + strings.TrimRight(sections, "\n") + "\n"
	if hasImport {
		out += importHeading + after
	}
	return out, nil
}

// Command docsections adds supplemental sections and publishes registry guides after tfplugindocs runs.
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
	checkNotes := flag.Bool("check-release-notes", false, "check whether the registry release notes match CHANGELOG.md")
	generator := flag.String("tfplugindocs", "", "run tfplugindocs with the remaining arguments")
	flag.Parse()
	var err error
	if *generator != "" {
		err = generate(context.Background(), *generator, flag.Args())
	} else {
		err = updateDocs(*dir, *checkNotes)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "docsections:", err)
		os.Exit(1)
	}
}

func updateDocs(dir string, checkNotes bool) error {
	if checkNotes {
		return checkReleaseNotes(dir, newRegistryLinks(dir))
	}
	return run(dir)
}

func run(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	sections, err := schemadocs.PageSections(context.Background(), provider.New("docs")(), os.DirFS("templates/_partials"), schemaprose.Timeouts{
		Default:              schemaprose.ShortDuration(provider.DefaultOperationTimeout),
		LongDefault:          schemaprose.ShortDuration(provider.DefaultLongOperationTimeout),
		ClusterUpdateDefault: schemaprose.ShortDuration(provider.DefaultClusterUpdateTimeout),
		Env:                  provider.EnvVar("OPERATION_TIMEOUT"),
	})
	if err != nil {
		return err
	}
	for _, page := range slices.Sorted(maps.Keys(sections)) {
		path := filepath.FromSlash(page) + ".md"
		raw, err := root.ReadFile(path)
		if err != nil {
			return fmt.Errorf("%s has no generated page: %w", page, err)
		}
		out, err := insert(string(raw), sections[page])
		if err != nil {
			return fmt.Errorf("%s: %w", filepath.Join(dir, path), err)
		}
		if err := root.WriteFile(path, []byte(out), 0o600); err != nil {
			return err
		}
	}
	return publishRegistryDocs(dir)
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

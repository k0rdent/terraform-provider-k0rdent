package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

const expectedRecord = "ci/tested-resource-attributes.tsv"

type field struct {
	resource, name string
}

func main() {
	record := flag.String("record", ".testing-matrix/attributes.tsv", "field checks recorded by acceptance")
	base := flag.String("base", "", "field checks recorded in the base revision")
	flag.Parse()
	if err := check(*record, *base, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "attributeproof:", err)
		os.Exit(1)
	}
}

func check(record, base string, output io.Writer) error {
	repo, err := os.OpenRoot(".")
	if err != nil {
		return err
	}
	defer repo.Close()

	documented, err := documentedFields(context.Background())
	if err != nil {
		return err
	}
	observed, err := readFields(repo, record)
	if err != nil {
		return err
	}
	expected, err := readFields(repo, expectedRecord)
	if err != nil {
		return err
	}
	prior := expected
	if base != "" {
		prior, err = readFields(repo, base)
		if err != nil {
			return err
		}
	}
	if err := compareFields(output, documented, observed, expected); err != nil {
		return err
	}
	fmt.Fprintf(output, "Documented managed fields with passing SDK checks: %d of %d\n", len(observed), len(documented))
	printChanges(output, "Recorded attribute changes", prior, observed)
	return nil
}

func readFields(repo *os.Root, path string) (map[field]bool, error) {
	raw, err := repo.ReadFile(path)
	if err != nil {
		return nil, err
	}
	fields := map[field]bool{}
	for row := range strings.SplitSeq(strings.TrimSuffix(string(raw), "\n"), "\n") {
		resourceName, name, ok := strings.Cut(row, "\t")
		if !ok || resourceName == "" || name == "" || strings.Contains(name, "\t") {
			return nil, fmt.Errorf("%s has an invalid attribute row %q", path, row)
		}
		key := field{resourceName, name}
		if fields[key] {
			return nil, fmt.Errorf("%s repeats %s.%s", path, resourceName, name)
		}
		fields[key] = true
	}
	return fields, nil
}

func documentedFields(ctx context.Context) (map[field]bool, error) {
	fields := map[field]bool{}
	for _, makeResource := range provider.New("attributeproof")().Resources(ctx) {
		managed := makeResource()
		var metadata resource.MetadataResponse
		managed.Metadata(ctx, resource.MetadataRequest{ProviderTypeName: provider.ProviderTypeName}, &metadata)
		var schema resource.SchemaResponse
		managed.Schema(ctx, resource.SchemaRequest{}, &schema)
		if schema.Diagnostics.HasError() {
			return nil, fmt.Errorf("%s schema returned errors: %v", metadata.TypeName, schema.Diagnostics)
		}
		for name, attr := range schema.Schema.Attributes {
			if described(attr) {
				fields[field{metadata.TypeName, name}] = true
			}
		}
		for name, block := range schema.Schema.Blocks {
			if described(block) {
				fields[field{metadata.TypeName, name}] = true
			}
		}
	}
	return fields, nil
}

func described(doc interface {
	GetDescription() string
	GetMarkdownDescription() string
}) bool {
	return strings.TrimSpace(doc.GetDescription()) != "" || strings.TrimSpace(doc.GetMarkdownDescription()) != ""
}

func compareFields(output io.Writer, documented, observed, expected map[field]bool) error {
	unknown := difference(observed, documented)
	if len(unknown) != 0 {
		return fmt.Errorf("observed fields lack a documented managed schema: %s", strings.Join(unknown, ", "))
	}
	if !maps.Equal(observed, expected) {
		printChanges(output, "Checked-in record changes", expected, observed)
		return errors.New("acceptance observations differ from ci/tested-resource-attributes.tsv")
	}
	return nil
}

func printChanges(output io.Writer, label string, before, after map[field]bool) {
	added, removed := difference(after, before), difference(before, after)
	fmt.Fprintf(output, "%s, %d added and %d removed\n", label, len(added), len(removed))
	for _, name := range added {
		fmt.Fprintf(output, "+ %s\n", name)
	}
	for _, name := range removed {
		fmt.Fprintf(output, "- %s\n", name)
	}
}

func difference(fields, others map[field]bool) []string {
	var names []string
	for key := range fields {
		if !others[key] {
			names = append(names, key.resource+"."+key.name)
		}
	}
	slices.Sort(names)
	return names
}

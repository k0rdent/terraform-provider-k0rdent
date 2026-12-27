package spec_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// Review each changed path against the pinned contract. A text match can
// describe a lifecycle value or another field. Only a flag declares deprecation.
func TestDeprecationInventory(t *testing.T) {
	raw, err := os.ReadFile("openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/deprecations.tsv")
	if err != nil {
		t.Fatal(err)
	}
	got, err := deprecationInventory(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		old := strings.Split(string(want), "\n")
		current := strings.Split(got, "\n")
		for _, line := range old {
			if !slices.Contains(current, line) {
				t.Logf("- %s", line)
			}
		}
		for _, line := range current {
			if !slices.Contains(old, line) {
				t.Logf("+ %s", line)
			}
		}
		t.Fatal("Review the deprecation changes in openapi.yaml and update only the affected rows in testdata/deprecations.tsv in path order.")
	}
}

var deprecationMarker = regexp.MustCompile(`(?i)deprecat|sunset|obsolete|retired|will be removed|no longer supported|being replaced by|legacy|superseded|backwards? compatibility|removed in a future|end of life|scheduled for removal|no longer recommended|discontinued|phased out`)

func deprecationInventory(raw []byte) (string, error) {
	// Read the source tree before OpenAPI decoding drops extensions or
	// collapses an explicit false into an absent flag.
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		return "", err
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return "", errors.New("expected exactly one YAML document")
	}
	rows := deprecationRows{}
	if err := rows.walk(doc.Content[0], ""); err != nil {
		return "", err
	}
	lines := make([]string, 0, len(rows))
	for path, evidence := range rows {
		lines = append(lines, path+"\t"+evidence)
	}
	slices.Sort(lines)
	return "path\tkind\tevidence\n" + strings.Join(lines, "\n") + "\n", nil
}

type deprecationRows map[string]string

var deprecationEscape = strings.NewReplacer("~", "~0", "/", "~1")

func (rows deprecationRows) walk(n *yaml.Node, path string) error {
	switch n.Kind {
	case yaml.MappingNode:
		return rows.mapping(n, path)
	case yaml.SequenceNode:
		seen := map[string]bool{}
		for i, item := range n.Content {
			key := deprecationItemKey(path, item, i)
			if seen[key] {
				return fmt.Errorf("%s has duplicate entry %q", path, key)
			}
			seen[key] = true
			if err := rows.walk(item, path+"/"+deprecationEscape.Replace(key)); err != nil {
				return err
			}
		}
	case yaml.ScalarNode:
		text := strings.Join(strings.Fields(n.Value), " ")
		if deprecationMarker.MatchString(text) {
			rows[path] = "text\t" + text
		}
	default:
		return fmt.Errorf("%s has an unsupported YAML node at line %d", path, n.Line)
	}
	return nil
}

// Parameter order and enum order don't identify a contract change.
func deprecationItemKey(path string, n *yaml.Node, index int) string {
	if strings.HasSuffix(path, "/enum") && n.Kind == yaml.ScalarNode {
		return n.Value
	}
	if strings.HasSuffix(path, "/parameters") && n.Kind == yaml.MappingNode {
		var location, name string
		for i := 0; i < len(n.Content); i += 2 {
			switch n.Content[i].Value {
			case "in":
				location = n.Content[i+1].Value
			case "name":
				name = n.Content[i+1].Value
			}
		}
		if location != "" && name != "" {
			return location + ":" + name
		}
	}
	return strconv.Itoa(index)
}

func (rows deprecationRows) mapping(n *yaml.Node, path string) error {
	fields := map[string]*yaml.Node{}
	for i := 0; i < len(n.Content); i += 2 {
		key := n.Content[i]
		if key.Kind != yaml.ScalarNode || key.ShortTag() == "!!merge" || strings.ContainsAny(key.Value, "\t\r\n") {
			return fmt.Errorf("unsupported YAML key at line %d", key.Line)
		}
		if fields[key.Value] != nil {
			return fmt.Errorf("%s has duplicate key %q", path, key.Value)
		}
		fields[key.Value] = n.Content[i+1]
	}
	for key, value := range fields {
		child := path + "/" + deprecationEscape.Replace(key)
		if err := rows.field(child, key, value, fields["deprecated"] != nil); err != nil {
			return err
		}
	}
	return nil
}

func (rows deprecationRows) field(path, key string, value *yaml.Node, flagged bool) error {
	kind := "text"
	switch {
	case key == "deprecated":
		if value.Kind != yaml.ScalarNode || value.ShortTag() != "!!bool" {
			return fmt.Errorf("%s must be a boolean", path)
		}
		rows[path] = "flag\t" + value.Value
		return nil
	case strings.HasPrefix(key, "x-deprecat") || key == "x-sunset":
		kind = "extension"
	case !flagged || (key != "description" && key != "summary"):
		return rows.walk(value, path)
	}
	if value.Kind != yaml.ScalarNode || value.ShortTag() != "!!str" {
		return fmt.Errorf("%s must be a string", path)
	}
	rows[path] = kind + "\t" + strings.Join(strings.Fields(value.Value), " ")
	return nil
}

func TestDeprecationInventoryDetectsChanges(t *testing.T) {
	const source = `parameters:
  - {in: query, name: size, deprecated: true, description: Use limit.}
  - {in: query, name: other}
schema:
  oneOf:
    - items: {description: Deprecated alias for id.}
`
	const want = "path\tkind\tevidence\n" +
		"/parameters/query:size/deprecated\tflag\ttrue\n" +
		"/parameters/query:size/description\ttext\tUse limit.\n" +
		"/schema/oneOf/0/items/description\ttext\tDeprecated alias for id.\n"
	if got, err := deprecationInventory([]byte(source)); err != nil || got != want {
		t.Fatalf("unexpected inventory %q, error %v", got, err)
	}
	lines := strings.Split(source, "\n")
	lines[1], lines[2] = lines[2], lines[1]
	if got, err := deprecationInventory([]byte(strings.Join(lines, "\n"))); err != nil || got != want {
		t.Fatalf("reordering parameters changed the inventory to %q, error %v", got, err)
	}
	for _, tc := range []struct{ name, before, after string }{
		{"new nested flag", "items: {", "items: {deprecated: false, "},
		{"removed flag", "deprecated: true, ", ""},
		{"changed flag", "true", "false"},
		{"changed advice", "Use limit.", "Use offset."},
		{"new prose", "name: other", "name: other, summary: DEPRECATED"},
		{"removed prose", "Deprecated alias", "Alias"},
		{"changed prose", "alias for id", "alias for uid"},
		{"moved parameter", "in: query", "in: header"},
		{"new extension", "name: other", "name: other, x-deprecated-reason: Use limit."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := strings.Replace(source, tc.before, tc.after, 1)
			got, err := deprecationInventory([]byte(changed))
			if err != nil {
				t.Fatal(err)
			}
			if got == want {
				t.Fatal("the inventory missed the change")
			}
		})
	}
	for _, invalid := range []string{"deprecated: 'true'", "deprecated: null", "deprecated: true\ndeprecated: false", "a: b\n---\ndeprecated: true"} {
		if _, err := deprecationInventory([]byte(invalid)); err == nil {
			t.Errorf("accepted ambiguous inventory input %q", invalid)
		}
	}
}

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/openapi"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

func main() {
	var spec string
	if len(os.Args) > 1 {
		spec = os.Args[1]
	} else if from := os.Getenv("CLIENTS_GO"); from != "" {
		spec = filepath.Join(from, "spec", "openapi.yaml")
	} else {
		fmt.Fprintln(os.Stderr, "apivisibility: pass the path to the full OpenAPI contract or set CLIENTS_GO to the upstream checkout's go/ directory")
		os.Exit(1)
	}
	if err := run(spec, filepath.Join("internal", "apiaudit", "data", "visibility.json"), os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "apivisibility:", err)
		os.Exit(1)
	}
}

type route struct {
	Method string `json:"method"`
	Path   string `json:"path"`
}

type visibility struct {
	Operations map[string][]string `json:"operations"`
	Routes     map[string]route    `json:"routes"`
	Source     struct {
		ReleaseTag string `json:"releaseTag"`
		SHA256     string `json:"sha256"`
	} `json:"source"`
	unresolved, disagreed, unrouted []string
}

func readVisibilityInput(path string) ([]byte, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(filepath.Dir(resolved))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.ReadFile(filepath.Base(resolved))
}

func run(spec, out string, stdout io.Writer) error {
	raw, err := readVisibilityInput(spec)
	if err != nil {
		return err
	}
	v, err := parse(raw)
	if err != nil {
		return err
	}
	source, sourceErr := readVisibilityInput(filepath.Join(filepath.Dir(spec), "SOURCE.json"))
	switch {
	case sourceErr == nil:
		var s struct {
			ReleaseTag string `json:"releaseTag"`
		}
		if parseErr := json.Unmarshal(source, &s); parseErr != nil {
			return fmt.Errorf("SOURCE.json: %w", parseErr)
		}
		v.Source.ReleaseTag = s.ReleaseTag
	case !errors.Is(sourceErr, os.ErrNotExist):
		return fmt.Errorf("SOURCE.json: %w", sourceErr)
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	if err := os.WriteFile(out, b.Bytes(), 0o600); err != nil {
		return err
	}

	w := cliout.New(stdout)
	w.Printf("operations: %d, routed: %d\n", len(v.Operations), len(v.Routes))
	counts := map[string]int{}
	for _, planes := range v.Operations {
		counts[strings.Join(planes, " + ")]++
	}
	for _, k := range slices.Sorted(maps.Keys(counts)) {
		w.Printf("  %-20s %d\n", k, counts[k])
	}
	if len(v.unrouted) > 0 {
		w.Printf("no method and path found: %s\n", strings.Join(v.unrouted, ", "))
	}
	if len(v.unresolved) > 0 {
		w.Printf("no visibility declared: %s\n", strings.Join(v.unresolved, ", "))
	}
	if len(v.disagreed) > 0 {
		w.Println("\nthe key and the description disagree, report upstream:")
		for _, d := range v.disagreed {
			w.Println("  " + d)
		}
	}
	return w.Err()
}

var (
	statedIn   = regexp.MustCompile(`\*\*Visibility:\*\*\s*([^\n]*?)\(x-visibility\)`)
	backticked = regexp.MustCompile("`(\\w+)`")
)

func parse(raw []byte) (*visibility, error) {
	sum := sha256.Sum256(raw)
	v := &visibility{Operations: map[string][]string{}, Routes: map[string]route{}}
	v.Source.SHA256 = hex.EncodeToString(sum[:])

	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		return nil, errors.New("the contract isn't one YAML document")
	}
	root := doc.Content[0]
	paths := openapi.Lookup(root, "paths")
	if paths == nil {
		return nil, errors.New("the contract has no paths")
	}
	if err := v.recordOperations(root, paths); err != nil {
		return nil, err
	}
	return v, nil
}

func (v *visibility) recordVisibility(name string, operation *yaml.Node) {
	declared := set(declaredVisibility(openapi.Lookup(operation, "x-visibility")))
	stated := set(describedVisibility(openapi.Scalar(openapi.Lookup(operation, "description"))))
	switch {
	case len(declared) != 0:
		v.Operations[name] = declared
		if len(stated) != 0 && !slices.Equal(declared, stated) {
			v.disagreed = append(v.disagreed, fmt.Sprintf("%s: x-visibility says %q, its description says %q", name, declared, stated))
		}
	case len(stated) != 0:
		v.Operations[name] = stated
	default:
		v.unresolved = append(v.unresolved, name)
	}
}

func operationRoutes(paths *yaml.Node) map[*yaml.Node]route {
	routes := map[*yaml.Node]route{}
	for path, item := range openapi.Entries(paths) {
		if !strings.HasPrefix(path.Value, "/") {
			continue
		}
		for method, operation := range openapi.Entries(item) {
			if openapi.IsMethod(method.Value) {
				routes[operation] = route{Method: strings.ToUpper(method.Value), Path: path.Value}
			}
		}
	}
	return routes
}

// recordOperations visits only operation-bearing structures. Examples and
// schemas can carry operationId fields without declaring API operations.
func (v *visibility) recordOperations(root, paths *yaml.Node) error {
	routes := operationRoutes(paths)
	for path, item := range openapi.Entries(paths) {
		if !strings.HasPrefix(path.Value, "/") {
			continue
		}
		if err := v.recordPathItem(item, routes); err != nil {
			return err
		}
	}
	if webhooks := openapi.Lookup(root, "webhooks"); webhooks != nil {
		for _, item := range openapi.Entries(webhooks) {
			if err := v.recordPathItem(item, routes); err != nil {
				return err
			}
		}
	}
	return nil
}

func (v *visibility) recordPathItem(item *yaml.Node, routes map[*yaml.Node]route) error {
	if ref := openapi.Scalar(openapi.Lookup(item, "$ref")); ref != "" {
		return fmt.Errorf("path item reference %q is unsupported; the operation inventory would be incomplete", ref)
	}
	for method, operation := range openapi.Entries(item) {
		if openapi.IsMethod(method.Value) {
			if err := v.recordOperation(operation, routes); err != nil {
				return err
			}
		}
	}
	return nil
}

func (v *visibility) recordOperation(operation *yaml.Node, routes map[*yaml.Node]route) error {
	if name := openapi.Scalar(openapi.Lookup(operation, "operationId")); name != "" {
		if r, ok := routes[operation]; ok {
			v.Routes[name] = r
		} else {
			v.unrouted = append(v.unrouted, name)
		}
		v.recordVisibility(name, operation)
	}
	if callbacks := openapi.Lookup(operation, "callbacks"); callbacks != nil {
		for _, callback := range openapi.Entries(callbacks) {
			if ref := openapi.Scalar(openapi.Lookup(callback, "$ref")); ref != "" {
				return fmt.Errorf("callback reference %q is unsupported; the operation inventory would be incomplete", ref)
			}
			for _, item := range openapi.Entries(callback) {
				if err := v.recordPathItem(item, routes); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func declaredVisibility(node *yaml.Node) []string {
	if node == nil {
		return nil
	}
	switch node.Kind {
	case yaml.ScalarNode:
		return []string{node.Value}
	case yaml.SequenceNode:
		var declared []string
		for _, child := range node.Content {
			declared = append(declared, openapi.Scalar(child))
		}
		return declared
	default:
		return nil
	}
}

func describedVisibility(description string) []string {
	section := statedIn.FindStringSubmatch(description)
	if section == nil {
		return nil
	}
	var stated []string
	for _, label := range backticked.FindAllStringSubmatch(section[1], -1) {
		stated = append(stated, label[1])
	}
	return stated
}

func set(s []string) []string {
	s = slices.Clone(s)
	slices.Sort(s)
	return slices.Compact(s)
}

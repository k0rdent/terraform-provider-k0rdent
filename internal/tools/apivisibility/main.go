// Command apivisibility writes internal/apiaudit/data/visibility.json from
// the pinned contract.
//
// Visibility is the difference between "the platform cannot do this" and "the
// platform can do this and a tenant may not ask", and those need completely
// different responses from completely different people. The contract records
// it per operation as `x-visibility`; nothing downstream records it, because
// the generated client is produced for one plane and simply omits the rest.
//
// # Why this parses YAML structure rather than searching text
//
// Two drafts got this wrong before it was right, in ways that both looked
// plausible.
//
// `x-visibility` takes two forms, a scalar and a block sequence, and the
// contract uses both. Handle only one and the reader falls silently through
// to whatever it finds next.
//
// And "next" is the trap. Searching forward from an operationId without
// bounding the window runs into the following operation and reports its
// visibility as this one's. That produced `createAddressPool: public` and
// `listAddressPools: internal`, which is backwards, and it survived a first
// review because an API that lets tenants create a pool they cannot list is
// odd but not impossible.
//
// Bounding the window forward is not enough either, because the description
// that also states the visibility sits *before* operationId in some
// operations and after it in others. A forward window then reads the next
// operation's prose and reports seventeen contradictions that do not exist.
//
// So the contract is decoded as YAML, and both keys are read from the
// mapping that holds operationId. The prose is then a real cross-check: every
// operation states its visibility twice, and a genuine disagreement is a
// contract defect worth reporting rather than silently resolving.
//
// Each operation's method and path template are recorded too, under
// "routes": the method key that holds the operation, under a path key of the
// top-level paths. The acceptance suite uses them to match every request the
// provider sent against the operation it called, so a request to an
// operator-only operation fails the run instead of passing unnoticed.
//
// The spec's sha256 and release tag are recorded beside the map, and a test
// in internal/apiaudit fails when they no longer match the pinned spec.
// Re-run from the repository root when the contract re-pins:
//
//	go run ./internal/tools/apivisibility [path/to/openapi.yaml]
//
// The default is a sibling k0rdent-clients checkout: the full contract,
// which names operator-only operations too.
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

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

func main() {
	spec := filepath.Join("..", "k0rdent-clients", "go", "spec", "openapi.yaml")
	if len(os.Args) > 1 {
		spec = os.Args[1]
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

func run(spec, out string, stdout io.Writer) error {
	raw, err := os.ReadFile(spec) //nolint:gosec // the contract the caller names
	if err != nil {
		return err
	}
	v, err := parse(raw)
	if err != nil {
		return err
	}
	if source, err := os.ReadFile(filepath.Join(filepath.Dir(spec), "SOURCE.json")); err == nil { //nolint:gosec // beside the contract
		var s struct {
			ReleaseTag string `json:"releaseTag"`
		}
		if err := json.Unmarshal(source, &s); err != nil {
			return fmt.Errorf("SOURCE.json: %w", err)
		}
		v.Source.ReleaseTag = s.ReleaseTag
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
	methods    = []string{"get", "put", "post", "delete", "patch", "head", "options", "trace"}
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
	paths := get(root, "paths")
	if paths == nil {
		return nil, errors.New("the contract has no paths")
	}
	// The operation mappings under paths, with the path and method that
	// hold each.
	routes := map[*yaml.Node]route{}
	for i := 0; i+1 < len(paths.Content); i += 2 {
		path, item := paths.Content[i].Value, paths.Content[i+1]
		if !strings.HasPrefix(path, "/") {
			continue
		}
		for j := 0; j+1 < len(item.Content); j += 2 {
			if method := item.Content[j].Value; slices.Contains(methods, method) {
				routes[item.Content[j+1]] = route{Method: strings.ToUpper(method), Path: path}
			}
		}
	}

	// Every mapping with an operationId, in the contract's order: the
	// operations under paths, and the ones under webhooks, which have no path.
	// A schema property named operationId holds a mapping, not a name, and
	// isn't one.
	var operations []*yaml.Node
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		if n.Kind == yaml.MappingNode && scalar(get(n, "operationId")) != "" {
			operations = append(operations, n)
		}
		for _, c := range n.Content {
			walk(c)
		}
	}
	walk(root)

	for _, op := range operations {
		name := scalar(get(op, "operationId"))
		if r, ok := routes[op]; ok {
			v.Routes[name] = r
		} else {
			v.unrouted = append(v.unrouted, name)
		}

		var declared []string
		switch x := get(op, "x-visibility"); {
		case x == nil:
		case x.Kind == yaml.ScalarNode:
			declared = []string{x.Value}
		case x.Kind == yaml.SequenceNode:
			for _, c := range x.Content {
				declared = append(declared, scalar(c))
			}
		}
		var stated []string
		if d := statedIn.FindStringSubmatch(scalar(get(op, "description"))); d != nil {
			for _, b := range backticked.FindAllStringSubmatch(d[1], -1) {
				stated = append(stated, b[1])
			}
		}

		if len(declared) == 0 && len(stated) == 0 {
			v.unresolved = append(v.unresolved, name)
			continue
		}
		declared, stated = set(declared), set(stated)
		if len(declared) > 0 && len(stated) > 0 && !slices.Equal(declared, stated) {
			v.disagreed = append(v.disagreed, fmt.Sprintf("%s: x-visibility says %q, its description says %q", name, declared, stated))
		}
		if len(declared) > 0 {
			v.Operations[name] = declared
		} else {
			v.Operations[name] = stated
		}
	}
	return v, nil
}

// get is the value of key in mapping m, or nil.
func get(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func scalar(n *yaml.Node) string {
	if n == nil || n.Kind != yaml.ScalarNode {
		return ""
	}
	return n.Value
}

func set(s []string) []string {
	s = slices.Clone(s)
	slices.Sort(s)
	return slices.Compact(s)
}

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/format"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/openapi"
)

const componentRefPrefix = "#/components/"

type source struct {
	ClientsCommit      string   `json:"clientsCommit,omitempty"`
	PreparedSpec       string   `json:"preparedSpec,omitempty"`
	PreparedSHA256     string   `json:"preparedSHA256"`
	ProviderSpecSHA256 string   `json:"providerSpecSHA256"`
	Contract           contract `json:"contract"`
	Operations         int      `json:"operations"`
	Paths              int      `json:"paths"`
	Components         int      `json:"components"`
}

type contract struct {
	ReleaseTag   string `json:"releaseTag"`
	SourceCommit string `json:"sourceCommit"`
	SHA256       string `json:"sha256"`
	Provenance   string `json:"provenance,omitempty"`
}

const (
	preparedSpec = "spec/prepared/openapi.yaml"
	preparedInfo = "spec/prepared/PREPARE.json"
)

func main() {
	var (
		from, commit, opsFile, out, sourceFile, contractOut string
		contractOnly                                        bool
	)
	flag.StringVar(&from, "from", "", "the directory containing spec/prepared/openapi.yaml and PREPARE.json")
	flag.StringVar(&commit, "commit", "", "optional upstream Go client commit for a spec taken from that checkout")
	flag.StringVar(&opsFile, "ops", "spec/operations.txt", "the operationIds to keep, one per line")
	flag.StringVar(&out, "out", "spec/openapi.yaml", "the filtered spec")
	flag.StringVar(&sourceFile, "source", "spec/SOURCE.json", "the source record")
	flag.BoolVar(&contractOnly, "contract", false, "only write -contract-out from -source")
	flag.StringVar(&contractOut, "contract-out", "contract.gen.go", "the contract constants")
	flag.Parse()

	var err error
	if contractOnly {
		err = writeContract(sourceFile, contractOut)
	} else {
		err = sync(from, commit, opsFile, out, sourceFile)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "clientspec: %v\n", err)
		os.Exit(1)
	}
}

func sync(from, commit, opsFile, out, sourceFile string) error {
	if from == "" {
		return errors.New("-from is required")
	}
	upstream, err := os.OpenRoot(from)
	if err != nil {
		return err
	}
	defer upstream.Close()
	raw, err := upstream.ReadFile(preparedSpec)
	if err != nil {
		return err
	}
	info, err := upstream.ReadFile(preparedInfo)
	if err != nil {
		return err
	}
	var prepared struct {
		Source contract `json:"source"`
	}
	if err = json.Unmarshal(info, &prepared); err != nil {
		return fmt.Errorf("%s: %w", preparedInfo, err)
	}
	ops, err := readOps(opsFile)
	if err != nil {
		return err
	}

	var doc yaml.Node
	if err = yaml.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("%s: %w", preparedSpec, err)
	}
	stats, err := filter(&doc, ops)
	if err != nil {
		return err
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err = enc.Encode(&doc); err != nil {
		return err
	}
	if err = enc.Close(); err != nil {
		return err
	}
	if err = os.WriteFile(out, buf.Bytes(), 0o600); err != nil {
		return err
	}

	preparedSum := sha256.Sum256(raw)
	providerSum := sha256.Sum256(buf.Bytes())
	rec := source{
		PreparedSHA256:     hex.EncodeToString(preparedSum[:]),
		ProviderSpecSHA256: hex.EncodeToString(providerSum[:]),
		Contract:           prepared.Source,
		Operations:         stats.operations,
		Paths:              stats.paths,
		Components:         stats.components,
	}
	if commit != "" {
		rec.ClientsCommit = commit
		rec.PreparedSpec = "go/" + preparedSpec
	}
	js, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	if err = os.WriteFile(sourceFile, append(js, '\n'), 0o600); err != nil {
		return err
	}
	fmt.Printf("clientspec: kept %d operations on %d paths and %d components\n",
		stats.operations, stats.paths, stats.components)
	return nil
}

func readFile(path string) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(filepath.Base(path))
}

func readOps(file string) (map[string]bool, error) {
	raw, err := readFile(file)
	if err != nil {
		return nil, err
	}
	ops := map[string]bool{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if ops[line] {
			return nil, fmt.Errorf("%s lists %s twice", file, line)
		}
		ops[line] = true
	}
	return ops, nil
}

type stats struct{ operations, paths, components int }

func filter(doc *yaml.Node, ops map[string]bool) (stats, error) {
	var st stats
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		return st, errors.New("not a YAML document")
	}
	root := doc.Content[0]

	paths := openapi.Lookup(root, "paths")
	if paths == nil {
		return st, errors.New("no paths")
	}
	components := openapi.Lookup(root, "components")
	responses := openapi.Lookup(components, "responses")
	selection := operationSelection{
		wanted: ops, found: map[string]bool{}, tags: map[string]bool{}, security: map[string]bool{},
		unsupportedMediaType: openapi.Lookup(responses, "UnsupportedMediaType"),
	}
	collectSecurity(openapi.Lookup(root, "security"), selection.security)
	var keptPaths []*yaml.Node
	for path, item := range openapi.Entries(paths) {
		kept, count := selection.keepOperations(item)
		if count == 0 {
			continue
		}
		item.Content = kept
		keptPaths = append(keptPaths, path, item)
		st.paths++
		st.operations += count
	}
	paths.Content = keptPaths

	var missing []string
	for id := range ops {
		if !selection.found[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return st, fmt.Errorf("not in the prepared spec: %s", strings.Join(missing, ", "))
	}

	filterTags(root, selection.tags)

	if components != nil {
		st.components = pruneComponents(components, paths, selection.security)
	}
	return st, nil
}

type operationSelection struct {
	wanted, found, tags, security map[string]bool
	unsupportedMediaType          *yaml.Node
}

func (s operationSelection) keepOperations(item *yaml.Node) ([]*yaml.Node, int) {
	var kept []*yaml.Node
	count := 0
	for key, operation := range openapi.Entries(item) {
		if !openapi.IsMethod(key.Value) {
			kept = append(kept, key, operation)
			continue
		}
		id := openapi.Scalar(openapi.Lookup(operation, "operationId"))
		if !s.wanted[id] {
			continue
		}
		if id == "mintToken" {
			correctTokenMediaType(operation, s.unsupportedMediaType)
		}
		s.found[id] = true
		count++
		kept = append(kept, key, operation)
		for _, tag := range seq(openapi.Lookup(operation, "tags")) {
			s.tags[tag.Value] = true
		}
		collectSecurity(openapi.Lookup(operation, "security"), s.security)
	}
	return kept, count
}

// The shared 415 says POST requests require JSON. Token requests also accept
// form data, so give that operation its own description and keep the shared
// response body schema. Leave an upstream operation-specific answer alone.
func correctTokenMediaType(operation, generic *yaml.Node) {
	response := openapi.Lookup(openapi.Lookup(operation, "responses"), "415")
	requestContent := openapi.Lookup(openapi.Lookup(operation, "requestBody"), "content")
	errorContent := openapi.Lookup(generic, "content")
	if openapi.Scalar(openapi.Lookup(response, "$ref")) != componentRefPrefix+"responses/UnsupportedMediaType" ||
		openapi.Lookup(requestContent, "application/json") == nil ||
		openapi.Lookup(requestContent, "application/x-www-form-urlencoded") == nil || errorContent == nil {
		return
	}
	response.Content = []*yaml.Node{
		{Kind: yaml.ScalarNode, Value: "description"},
		{Kind: yaml.ScalarNode, Style: yaml.LiteralStyle, Value: "The request Content-Type must be `application/json` or\n" +
			"`application/x-www-form-urlencoded`, the two media types this token\n" +
			"endpoint accepts. The response carries the standard error envelope.\n"},
		{Kind: yaml.ScalarNode, Value: "content"},
		errorContent,
	}
}

func pruneComponents(components, paths *yaml.Node, security map[string]bool) int {
	reached := reachableComponents(components, paths)
	n := 0
	var keptSections []*yaml.Node
	for section, entries := range openapi.Entries(components) {
		var kept []*yaml.Node
		for name, value := range openapi.Entries(entries) {
			keep := reached[componentRefPrefix+section.Value+"/"+name.Value]
			if section.Value == "securitySchemes" {
				keep = security[name.Value]
			}
			if keep {
				kept = append(kept, name, value)
				n++
			}
		}
		if len(kept) == 0 {
			continue
		}
		entries.Content = kept
		keptSections = append(keptSections, section, entries)
	}
	components.Content = keptSections
	return n
}

func reachableComponents(components, paths *yaml.Node) map[string]bool {
	reached := map[string]bool{}
	queue := refs(paths, nil)
	for len(queue) > 0 {
		ref := queue[0]
		queue = queue[1:]
		if reached[ref] {
			continue
		}
		reached[ref] = true
		section, name, ok := splitRef(ref)
		if !ok {
			continue
		}
		if node := openapi.Lookup(openapi.Lookup(components, section), name); node != nil {
			queue = refs(node, queue)
		}
	}
	return reached
}

// refs appends every component reference under node: each $ref value, and
// each discriminator mapping value, which names a schema without a $ref key.
func refs(node *yaml.Node, out []string) []string {
	switch node.Kind {
	case yaml.MappingNode:
		for key, value := range openapi.Entries(node) {
			switch {
			case key.Value == "$ref" && value.Kind == yaml.ScalarNode:
				out = append(out, value.Value)
			case key.Value == "mapping" && value.Kind == yaml.MappingNode:
				out = discriminatorRefs(value, out)
			default:
				out = refs(value, out)
			}
		}
	case yaml.SequenceNode, yaml.DocumentNode:
		for _, c := range node.Content {
			out = refs(c, out)
		}
	}
	return out
}

func discriminatorRefs(mapping *yaml.Node, out []string) []string {
	for _, value := range openapi.Entries(mapping) {
		if strings.HasPrefix(value.Value, componentRefPrefix) {
			out = append(out, value.Value)
		}
	}
	return out
}

func splitRef(ref string) (section, name string, ok bool) {
	rest, ok := strings.CutPrefix(ref, componentRefPrefix)
	if !ok {
		return "", "", false
	}
	section, name, ok = strings.Cut(rest, "/")
	if !ok || strings.Contains(name, "/") {
		return "", "", false
	}
	name = strings.ReplaceAll(strings.ReplaceAll(name, "~1", "/"), "~0", "~")
	return section, name, true
}

func collectSecurity(node *yaml.Node, into map[string]bool) {
	for _, req := range seq(node) {
		for i := 0; i < len(req.Content); i += 2 {
			into[req.Content[i].Value] = true
		}
	}
}

func filterTags(root *yaml.Node, used map[string]bool) {
	if list := openapi.Lookup(root, "tags"); list != nil {
		list.Content = slices.DeleteFunc(list.Content, func(t *yaml.Node) bool {
			return !used[openapi.Scalar(openapi.Lookup(t, "name"))]
		})
	}
	if groups := openapi.Lookup(root, "x-tagGroups"); groups != nil {
		groups.Content = slices.DeleteFunc(groups.Content, func(g *yaml.Node) bool {
			members := openapi.Lookup(g, "tags")
			if members == nil {
				return true
			}
			members.Content = slices.DeleteFunc(members.Content, func(t *yaml.Node) bool {
				return !used[t.Value]
			})
			return len(members.Content) == 0
		})
	}
}

func seq(n *yaml.Node) []*yaml.Node {
	if n == nil || n.Kind != yaml.SequenceNode {
		return nil
	}
	return n.Content
}

func writeContract(sourceFile, out string) error {
	raw, err := readFile(sourceFile)
	if err != nil {
		return err
	}
	var rec source
	if err = json.Unmarshal(raw, &rec); err != nil {
		return fmt.Errorf("%s: %w", sourceFile, err)
	}
	c := rec.Contract
	if c.ReleaseTag == "" || c.SourceCommit == "" || c.SHA256 == "" {
		return fmt.Errorf("%s has no contract release, commit and hash", sourceFile)
	}
	src := fmt.Sprintf(`// Code generated by internal/tools/clientspec from spec/SOURCE.json. DO NOT EDIT.

package k0rdent

// The k0rdent API contract this client is generated from. ContractSHA256 is
// the pin: the hash of the release asset the prepared spec was made from.
const (
	// ContractRelease is the k0rdent API release tag.
	ContractRelease = %q
	// ContractCommit is the commit the release was cut from.
	ContractCommit = %q
	// ContractSHA256 is the SHA-256 of the release's openapi.yaml asset.
	ContractSHA256 = %q
)
`, c.ReleaseTag, c.SourceCommit, c.SHA256)
	formatted, err := format.Source([]byte(src))
	if err != nil {
		return err
	}
	return os.WriteFile(out, formatted, 0o600)
}

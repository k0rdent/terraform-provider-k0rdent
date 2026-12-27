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
// So both keys are located as siblings of operationId in the same mapping, by
// indentation. The prose is then a real cross-check: every operation states
// its visibility twice, and a genuine disagreement is a contract defect worth
// reporting rather than silently resolving.
//
// Each operation's method and path template are recorded too, under
// "routes". They are found the same way, by indentation: the key one level
// out from operationId is the method, and the one out from that is the path.
// The acceptance suite uses them to match every request the provider sent
// against the operation it called, so a request to an operator-only
// operation fails the run instead of passing unnoticed.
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

	fmt.Fprintf(stdout, "operations: %d, routed: %d\n", len(v.Operations), len(v.Routes))
	counts := map[string]int{}
	for _, planes := range v.Operations {
		counts[strings.Join(planes, " + ")]++
	}
	for _, k := range slices.Sorted(maps.Keys(counts)) {
		fmt.Fprintf(stdout, "  %-20s %d\n", k, counts[k])
	}
	if len(v.unrouted) > 0 {
		fmt.Fprintf(stdout, "no method and path found: %s\n", strings.Join(v.unrouted, ", "))
	}
	if len(v.unresolved) > 0 {
		fmt.Fprintf(stdout, "no visibility declared: %s\n", strings.Join(v.unresolved, ", "))
	}
	if len(v.disagreed) > 0 {
		fmt.Fprintln(stdout, "\nthe key and the description disagree, report upstream:")
		for _, d := range v.disagreed {
			fmt.Fprintln(stdout, "  "+d)
		}
	}
	return nil
}

var (
	operationID = regexp.MustCompile(`^(\s+)operationId:\s*(\w+)\s*$`)
	statedIn    = regexp.MustCompile(`\*\*Visibility:\*\*\s*([^\n]*?)\(x-visibility\)`)
	backticked  = regexp.MustCompile("`(\\w+)`")
	methods     = []string{"get", "put", "post", "delete", "patch", "head", "options", "trace"}
)

func indent(s string) int { return len(s) - len(strings.TrimLeft(s, " ")) }

func parse(raw []byte) (*visibility, error) {
	sum := sha256.Sum256(raw)
	lines := strings.Split(string(raw), "\n")
	v := &visibility{Operations: map[string][]string{}, Routes: map[string]route{}}
	v.Source.SHA256 = hex.EncodeToString(sum[:])

	pathsAt := slices.Index(lines, "paths:")
	if pathsAt < 0 {
		return nil, errors.New("the contract has no paths: line")
	}
	opener := func(j int, ind int) bool { return strings.TrimSpace(lines[j]) != "" && indent(lines[j]) < ind }
	// siblings is the lines of the mapping the key at line i belongs to.
	siblings := func(i int) (int, int) {
		ind := indent(lines[i])
		lo, hi := i, i
		for lo > 0 && !opener(lo-1, ind) {
			lo--
		}
		for hi+1 < len(lines) && !opener(hi+1, ind) {
			hi++
		}
		return lo, hi
	}
	sibling := func(lo, hi, ind int, key string) int {
		rx := regexp.MustCompile(fmt.Sprintf(`^\s{%d}%s:`, ind, regexp.QuoteMeta(key)))
		for j := lo; j <= hi; j++ {
			if rx.MatchString(lines[j]) {
				return j
			}
		}
		return -1
	}
	// enclosing is the key of the mapping the line at i sits inside.
	enclosing := func(i int) (int, string) {
		ind := indent(lines[i])
		for j := i - 1; j >= 0; j-- {
			if opener(j, ind) {
				return j, strings.TrimRight(strings.TrimSpace(lines[j]), ":")
			}
		}
		return -1, ""
	}

	for i, line := range lines {
		m := operationID.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		name, ind := m[2], indent(line)
		lo, hi := siblings(i)

		mj, method := enclosing(i)
		pj, path := -1, ""
		if mj >= 0 {
			pj, path = enclosing(mj)
		}
		if slices.Contains(methods, method) && strings.HasPrefix(path, "/") && pj > pathsAt && indent(lines[pj]) == 2 {
			v.Routes[name] = route{Method: strings.ToUpper(method), Path: path}
		} else {
			v.unrouted = append(v.unrouted, name)
		}

		var declared []string
		if j := sibling(lo, hi, ind, "x-visibility"); j >= 0 {
			if rest := strings.TrimSpace(strings.SplitN(lines[j], ":", 2)[1]); rest != "" {
				declared = []string{rest}
			} else {
				for k := j + 1; k <= hi && strings.HasPrefix(strings.TrimSpace(lines[k]), "- "); k++ {
					declared = append(declared, strings.TrimSpace(strings.TrimSpace(lines[k])[2:]))
				}
			}
		}
		var stated []string
		if j := sibling(lo, hi, ind, "description"); j >= 0 {
			block := strings.Join(lines[j:min(j+12, hi+1)], "\n")
			if d := statedIn.FindStringSubmatch(block); d != nil {
				for _, b := range backticked.FindAllStringSubmatch(d[1], -1) {
					stated = append(stated, b[1])
				}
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

func set(s []string) []string {
	s = slices.Clone(s)
	slices.Sort(s)
	return slices.Compact(s)
}

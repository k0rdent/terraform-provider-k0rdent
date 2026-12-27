// Command publictext fails when tracked text doesn't belong in a public repo:
// ticket keys, internal links and hosts, people, home paths, deal names, AI
// trailers. The rules are .github/public-text/denylist.txt, and hashed.txt for
// names that file shouldn't spell out. Each allowed exception is a line in
// allowlist.txt beside them.
//
// GitHub's secret scanning can't hold custom patterns on a public repo, so
// this is the only gate for these. gitleaks covers secrets.
//
// Usage, from anywhere in the repository:
//
//	go run ./internal/tools/publictext            every tracked file, as it is on disk
//	go run ./internal/tools/publictext FILE...    those tracked files only
//	go run ./internal/tools/publictext --staged   what the next commit adds, from the index
//	go run ./internal/tools/publictext --hash NAME FLAGS WORD
//	    the hashed.txt line for WORD
//	go run ./internal/tools/publictext --commits RANGE --text NAME FILE
//	    the messages of the commits in RANGE, their authors and committers
//	    under the ai-tool rule, and FILE's text reported as NAME, such as a
//	    pull request's title. Each repeats.
//
// Exits 0 when clean, 1 on a hit, 2 when it can't run.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	denyFile   = ".github/public-text/denylist.txt"
	hashedFile = ".github/public-text/hashed.txt"
	allowFile  = ".github/public-text/allowlist.txt"
	// maxParts is the most "-" and "." separated parts a hashed name may have.
	maxParts = 4
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// errCantRun is a failure to run, exit 2, never a clean pass.
type errCantRun struct{ msg string }

func (e errCantRun) Error() string { return e.msg }

func cantRun(format string, args ...any) error { return errCantRun{fmt.Sprintf(format, args...)} }

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "--hash" {
		line, err := hashLine(args[1:])
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		fmt.Fprintln(stdout, line)
		return 0
	}
	hits, err := check(args, stdout)
	if err != nil {
		fmt.Fprintf(stderr, "public text: %v\n", err)
		return 2
	}
	if hits > 0 {
		return 1
	}
	return 0
}

func digest(word, flags string) string {
	if flags == "i" {
		word = strings.ToLower(word)
	}
	sum := sha256.Sum256([]byte(word))
	return hex.EncodeToString(sum[:])
}

var separator = regexp.MustCompile(`[-.]`)

func hashLine(args []string) (string, error) {
	if len(args) != 3 || (args[1] != "i" && args[1] != "-") {
		return "", errors.New("usage: publictext --hash NAME i|- WORD")
	}
	if len(separator.Split(strings.Trim(args[2], "-."), -1)) > maxParts {
		return "", fmt.Errorf("publictext: a hashed name has at most %d parts split at \"-\" or \".\"", maxParts)
	}
	return fmt.Sprintf("%s:%s:%s", args[0], args[1], digest(args[2], args[1])), nil
}

type rule struct {
	name, pattern string
	rx            *regexp.Regexp
}

type allow struct{ path, match *regexp.Regexp }

type rules struct {
	deny   []rule
	hashed map[string]map[string]string // flags, then sha256, to the rule's name
	allows []allow
}

// eachEntry calls f with each line of a rules file that isn't blank or a
// comment, and where it is.
func eachEntry(path string, f func(where, line string) error) error {
	raw, err := os.ReadFile(path) //nolint:gosec // a rules file in this repository
	if err != nil {
		return cantRun("can't read %s: %v", path, err)
	}
	for n, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		if t := strings.TrimSpace(line); t != "" && !strings.HasPrefix(t, "#") {
			if err := f(fmt.Sprintf("%s:%d", path, n+1), line); err != nil {
				return err
			}
		}
	}
	return nil
}

func compile(where, pattern string) (*regexp.Regexp, error) {
	rx, err := regexp.Compile(pattern)
	if err != nil {
		return nil, cantRun("%s: %q is not a valid regular expression: %v", where, pattern, err)
	}
	return rx, nil
}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

func loadRules() (rules, error) {
	r := rules{hashed: map[string]map[string]string{"i": {}, "-": {}}}
	err := eachEntry(denyFile, func(where, line string) error {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 || (parts[1] != "i" && parts[1] != "-") || parts[2] == "" {
			return cantRun("%s is not NAME:FLAGS:REGEX", where)
		}
		rx, err := compile(where, map[string]string{"i": "(?i)", "-": ""}[parts[1]]+parts[2])
		r.deny = append(r.deny, rule{name: parts[0], pattern: parts[2], rx: rx})
		return err
	})
	if err == nil {
		err = eachEntry(hashedFile, func(where, line string) error {
			parts := strings.SplitN(line, ":", 3)
			if len(parts) != 3 || r.hashed[parts[1]] == nil || !sha256Hex.MatchString(parts[2]) {
				return cantRun("%s is not NAME:FLAGS:SHA256", where)
			}
			r.hashed[parts[1]][parts[2]] = parts[0]
			return nil
		})
	}
	if err == nil {
		err = eachEntry(allowFile, func(where, line string) error {
			pathRx, matchRx, ok := strings.Cut(line, ":")
			if !ok || pathRx == "" || matchRx == "" {
				return cantRun("%s is not PATH_REGEX:MATCH_REGEX", where)
			}
			p, perr := compile(where, pathRx)
			m, merr := compile(where, matchRx)
			r.allows = append(r.allows, allow{p, m})
			return errors.Join(perr, merr)
		})
	}
	return r, err
}

func (r rules) allowed(path, tok string) bool {
	for _, a := range r.allows {
		if a.path.MatchString(path) && a.match.MatchString(tok) {
			return true
		}
	}
	return false
}

var word = regexp.MustCompile(`#?[A-Za-z0-9][A-Za-z0-9._-]*`)

type hashedHit struct{ rule, tok string }

// hashedHits is each (rule, word) a line breaks in hashed.txt. A word is cut
// at each "-" and ".", and every run of whole parts is tried, with and without
// the mark after it: a name inside a longer word, a host under a subdomain and
// a prefix such as "#name-" all match.
func (r rules) hashedHits(line string) []hashedHit {
	var hits []hashedHit
	for _, w := range word.FindAllString(line, -1) {
		w = strings.TrimRight(w, ".-")
		cuts, ends := []int{0}, []int{}
		for i := range len(w) {
			if w[i] == '-' || w[i] == '.' {
				cuts = append(cuts, i+1)
				ends = append(ends, i)
			}
		}
		ends = append(ends, len(w))
		var tries []string
		// A run is at most maxParts parts, so a long hyphenated or dotted word
		// costs a few tries per part rather than one per pair of parts.
		for n, a := range cuts {
			for _, b := range ends[n:min(n+maxParts, len(ends))] {
				tries = append(tries, w[a:b], w[a:min(b+1, len(w))])
			}
		}
		slices.Sort(tries)
		for _, t := range slices.Compact(tries) {
			for _, flags := range []string{"i", "-"} {
				if name, ok := r.hashed[flags][digest(t, flags)]; ok {
					hits = append(hits, hashedHit{name, t})
				}
			}
		}
	}
	return hits
}

func git(args ...string) ([]byte, error) {
	var stderr bytes.Buffer
	cmd := exec.Command("git", args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, cantRun("git %s failed: %s", strings.Join(args, " "), strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// source is a text to scan: a file's path, or a name such as "title".
type source struct {
	name string
	data []byte
}

type hit struct {
	path string
	line int
	tok  string
}

type report struct {
	keys []string // rule name and pattern, in the order first hit
	hits map[string][]hit
	rule map[string][2]string
}

func (rep *report) add(name, pattern string, h hit) {
	key := name + "\x00" + pattern
	if _, ok := rep.hits[key]; !ok {
		rep.keys = append(rep.keys, key)
		rep.rule[key] = [2]string{name, pattern}
	}
	rep.hits[key] = append(rep.hits[key], h)
}

func check(args []string, stdout io.Writer) (int, error) {
	start, err := os.Getwd()
	if err != nil {
		return 0, cantRun("%v", err)
	}
	top, err := git("rev-parse", "--show-toplevel")
	if err != nil {
		return 0, err
	}
	if err = os.Chdir(strings.TrimSpace(string(top))); err != nil {
		return 0, cantRun("%v", err)
	}
	r, err := loadRules()
	if err != nil {
		return 0, err
	}

	var toolRules []rule
	for _, ru := range r.deny {
		if ru.name == "ai-tool" {
			toolRules = append(toolRules, ru)
		}
	}

	staged := len(args) > 0 && args[0] == "--staged"
	textMode := len(args) > 0 && (args[0] == "--commits" || args[0] == "--text")
	// texts are scanned instead of files. identities are each commit's author
	// and committer, "Name <address>", checked under the ai-tool rule only: a
	// person's own name and address belong there.
	var texts, identities []source
	var paths []string
	commits := 0
	switch {
	case textMode:
		for len(args) > 0 {
			switch {
			case args[0] == "--commits" && len(args) > 1:
				log, err := git("log", "-z", "--format=%H%n%an <%ae>%n%cn <%ce>%n%B", "--end-of-options", args[1], "--")
				if err != nil {
					return 0, err
				}
				for _, entry := range bytes.Split(log, []byte{0}) {
					if len(entry) == 0 {
						continue
					}
					parts := append(bytes.SplitN(entry, []byte("\n"), 4), nil, nil, nil)
					commit := "commit " + string(parts[0])[:min(12, len(parts[0]))]
					texts = append(texts, source{commit, parts[3]})
					identities = append(identities, source{commit + " author", parts[1]}, source{commit + " committer", parts[2]})
					commits++
				}
				args = args[2:]
			case args[0] == "--text" && len(args) > 2:
				file := args[2]
				if !filepath.IsAbs(file) {
					file = filepath.Join(start, file)
				}
				data, err := os.ReadFile(file) //nolint:gosec // the file the caller names
				if err != nil {
					return 0, cantRun("can't read %s: %v", args[2], err)
				}
				texts = append(texts, source{args[1], data})
				args = args[3:]
			default:
				return 0, cantRun("--commits RANGE and --text NAME FILE go together, and with nothing else")
			}
		}
		if len(identities) > 0 && len(toolRules) == 0 {
			return 0, cantRun("%s has no ai-tool rule to check commit authors and committers against", denyFile)
		}
	case staged:
		if len(args) > 1 {
			return 0, cantRun("--staged takes no files")
		}
		out, err := git("diff", "--cached", "--name-only", "--diff-filter=ACMR", "-z")
		if err != nil {
			return 0, err
		}
		paths = nonEmpty(strings.Split(string(out), "\x00"))
	default:
		out, err := git(append([]string{"ls-files", "-z", "--"}, args...)...)
		if err != nil {
			return 0, err
		}
		paths = nonEmpty(strings.Split(string(out), "\x00"))
		if len(args) > 0 && len(paths) == 0 {
			return 0, cantRun("none of %s is tracked", strings.Join(args, " "))
		}
	}

	rep := &report{hits: map[string][]hit{}, rule: map[string][2]string{}}
	scan := func(path string, data []byte, rs []rule, useHashed bool) {
		for n, line := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
			for _, ru := range rs {
				for _, tok := range ru.rx.FindAllString(line, -1) {
					if !r.allowed(path, tok) {
						rep.add(ru.name, ru.pattern, hit{path, n + 1, tok})
					}
				}
			}
			if !useHashed {
				continue
			}
			for _, h := range r.hashedHits(line) {
				if !r.allowed(path, h.tok) {
					rep.add(h.rule, "a word in "+hashedFile, hit{path, n + 1, h.tok})
				}
			}
		}
	}
	for _, t := range texts {
		scan(t.name, t.data, r.deny, true)
	}
	for _, path := range paths {
		data, err := content(path, staged)
		if err != nil {
			return 0, err
		}
		// Binary, as grep -I would skip it.
		if data != nil && !bytes.Contains(data[:min(8000, len(data))], []byte{0}) {
			scan(path, data, r.deny, true)
		}
	}
	for _, id := range identities {
		scan(id.name, id.data, toolRules, false)
	}

	annotate := os.Getenv("GITHUB_ACTIONS") == "true"
	total := 0
	for _, key := range rep.keys {
		name, pattern := rep.rule[key][0], rep.rule[key][1]
		found := rep.hits[key]
		fmt.Fprintf(stdout, "== %s (%d hits) /%s/\n", name, len(found), pattern)
		for _, h := range found {
			path, tok := shown(h.path), shown(h.tok)
			fmt.Fprintf(stdout, "%s:%d:%s\n", path, h.line, tok)
			switch {
			case annotate && textMode:
				fmt.Fprintf(stdout, "::error title=public text::%s\n", esc(fmt.Sprintf("rule %s matched %s in %s line %d", name, strconv.Quote(tok), path, h.line), false))
			case annotate:
				fmt.Fprintf(stdout, "::error file=%s,line=%d::%s\n", esc(path, true), h.line, esc(fmt.Sprintf("public text rule %s matched %s", name, strconv.Quote(tok)), false))
			}
		}
		fmt.Fprintln(stdout)
		total += len(found)
	}

	where := fmt.Sprintf("%d tracked file(s)", len(paths))
	switch {
	case textMode:
		where = fmt.Sprintf("%d commit message(s) and %d text(s)", commits, len(texts)-commits)
	case staged:
		where = fmt.Sprintf("%d staged file(s)", len(paths))
	}
	fmt.Fprintf(stdout, "public text: %d hit(s) in %s\n", total, where)
	if total > 0 {
		fmt.Fprintf(stdout, "Reword each hit, or add a narrow PATH:MATCH line to %s when it is meant to be there.\n", allowFile)
	}
	return total, nil
}

func nonEmpty(s []string) []string {
	return slices.DeleteFunc(s, func(p string) bool { return p == "" })
}

// content is a path's bytes, from the index when staged, or nil when the
// working tree has no file there: deleted, or a submodule.
func content(path string, staged bool) ([]byte, error) {
	if staged {
		return git("show", ":"+path)
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, nil //nolint:nilerr // a file that isn't there has nothing to scan
	}
	data, err := os.ReadFile(path) //nolint:gosec // a tracked file
	if err != nil {
		return nil, cantRun("can't read %s: %v", path, err)
	}
	return data, nil
}

// esc escapes s for a workflow command, so it can't end the command early.
func esc(s string, prop bool) string {
	s = strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(s)
	if prop {
		s = strings.NewReplacer(":", "%3A", ",", "%2C").Replace(s)
	}
	return s
}

// shown is s with control characters escaped, and without the "##[" the
// Actions runner reads as a command anywhere in a line.
func shown(s string) string {
	q := strconv.QuoteToGraphic(s)
	return strings.ReplaceAll(q[1:len(q)-1], "##[", `#\x23[`)
}

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/publictext"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

type errCantRun struct{ msg string }

func (e errCantRun) Error() string { return e.msg }

func cantRun(format string, args ...any) error { return errCantRun{fmt.Sprintf(format, args...)} }

func unreadable(path string, err error) error { return cantRun("can't read %s: %v", path, err) }

func run(args []string, stdout, stderr io.Writer) int {
	out, errOut := cliout.New(stdout), cliout.New(stderr)
	if len(args) > 0 && args[0] == "--hash" {
		line, err := publictext.HashLine(args[1:])
		if err == nil {
			out.Println(line)
			err = out.Err()
		}
		if err != nil {
			errOut.Println(err)
			return 2
		}
		return 0
	}
	var hits int
	var err error
	if len(args) > 0 && args[0] == "--docs-style" {
		hits, err = docsStyle(args[1:], out)
	} else {
		hits, err = check(args, out)
	}
	if err == nil {
		err = out.Err()
	}
	if err != nil {
		errOut.Printf("public text: %v\n", err)
		return 2
	}
	if hits > 0 {
		return 1
	}
	return 0
}

func gitOutput(cmd *exec.Cmd) ([]byte, error) {
	if err := execpath.CheckGitOperation(cmd.Args[1:]); err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	if err := execpath.Pin(cmd); err != nil {
		return nil, cantRun("git %s failed: %v", strings.Join(cmd.Args[1:], " "), err)
	}
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, cantRun("git %s failed: %s", strings.Join(cmd.Args[1:], " "), strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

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
	keys []string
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

func check(args []string, stdout *cliout.Writer) (int, error) {
	start, err := os.Getwd()
	if err != nil {
		return 0, cantRun("%v", err)
	}
	top, err := gitOutput(exec.Command("git", "rev-parse", "--show-toplevel"))
	if err != nil {
		return 0, err
	}
	if err = os.Chdir(strings.TrimSpace(string(top))); err != nil {
		return 0, cantRun("%v", err)
	}
	r, err := publictext.Load(os.DirFS("."))
	if err != nil {
		return 0, err
	}
	if err = loadPrivateWords(&r, start); err != nil {
		return 0, err
	}

	toolRules := identityRules(r.Deny)
	staged := len(args) > 0 && args[0] == "--staged"
	textMode := len(args) > 0 && (args[0] == "--commits" || args[0] == "--text")
	in, err := readScanInput(args, start, staged, textMode, len(toolRules) > 0)
	if err != nil {
		return 0, err
	}

	rep := &report{hits: map[string][]hit{}, rule: map[string][2]string{}}
	for _, t := range in.texts {
		rep.scan(r, t.name, t.data, r.Deny, true)
	}
	if err := rep.scanHistory(r, in.history); err != nil {
		return 0, err
	}
	if err := rep.scanFiles(r, in.paths, staged); err != nil {
		return 0, err
	}
	for _, id := range in.identities {
		rep.scan(r, id.name, id.data, toolRules, false)
	}

	total := rep.print(stdout, os.Getenv("GITHUB_ACTIONS") == "true", textMode)
	stdout.Printf("public text: %d hit(s) in %s\n", total, in.where(textMode, staged))
	if total > 0 {
		stdout.Printf("Reword each hit. Rules that permit exceptions use narrow PATH:MATCH lines in %s.\n", publictext.AllowFile)
	}
	return total, nil
}

func (rep *report) scanFiles(r publictext.Rules, paths []string, staged bool) error {
	root, err := os.OpenRoot(".")
	if err != nil {
		return cantRun("%v", err)
	}
	defer root.Close()
	for _, path := range paths {
		data, err := content(root, path, staged)
		if err != nil {
			return err
		}
		if data != nil {
			rep.scan(r, path, data, r.Deny, true)
		}
	}
	return nil
}

func identityRules(rules []publictext.Rule) []publictext.Rule {
	var toolRules []publictext.Rule
	for _, ru := range rules {
		if ru.Name == "ai-tool" {
			toolRules = append(toolRules, ru)
		}
	}

	return toolRules
}

func readScanInput(args []string, start string, staged, textMode, hasIdentityRules bool) (scanned, error) {
	var err error
	var in scanned
	switch {
	case textMode:
		in, err = readTexts(args, start)
		if err == nil && len(in.identities) > 0 && !hasIdentityRules {
			err = cantRun("%s has no ai-tool rule to check commit authors and committers against", publictext.DenyFile)
		}
	case staged && len(args) > 1:
		err = cantRun("--staged takes no files")
	default:
		in.paths, err = trackedPaths(args, staged)
	}
	return in, err
}

type scanned struct {
	texts, identities []source
	paths             []string
	history           []historyCommit
}

func (in scanned) where(textMode, staged bool) string {
	switch {
	case textMode:
		return fmt.Sprintf("%d commit(s) and %d text(s)", len(in.history), len(in.texts)-len(in.history))
	case staged:
		return fmt.Sprintf("%d staged file(s)", len(in.paths))
	}
	return fmt.Sprintf("%d tracked file(s)", len(in.paths))
}

func readTexts(args []string, start string) (scanned, error) {
	var in scanned
	for len(args) > 0 {
		switch {
		case args[0] == "--commits" && len(args) > 1:
			if err := in.addCommits(args[1]); err != nil {
				return in, err
			}
			args = args[2:]
		case args[0] == "--text" && len(args) > 2:
			file := args[2]
			if !filepath.IsAbs(file) {
				file = filepath.Join(start, file)
			}
			data, err := cliout.ReadSelectedFile(file)
			if err != nil {
				return in, unreadable(args[2], err)
			}
			in.texts = append(in.texts, source{args[1], data})
			args = args[3:]
		default:
			return in, cantRun("--commits RANGE and --text NAME FILE go together, and with nothing else")
		}
	}
	return in, nil
}

func (in *scanned) addCommits(revisions string) error {
	// #nosec G204 G702 -- gitOutput checks the log operation and pins the selected Git path to an absolute regular file. The revision set is one operand after --end-of-options and the message format is fixed.
	log, err := gitOutput(exec.Command("git", "log", "-z", "--format=%H%n%an <%ae>%n%cn <%ce>%n%B", "--end-of-options", revisions, "--"))
	if err != nil {
		return err
	}
	for _, entry := range bytes.Split(log, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		parts := bytes.SplitN(entry, []byte("\n"), 4)
		if len(parts) != 4 {
			return cantRun("invalid Git commit record")
		}
		commit, err := newHistoryCommit(string(parts[0]))
		if err != nil {
			return err
		}
		in.texts = append(in.texts, source{commit.label(), parts[3]})
		in.identities = append(in.identities, source{commit.label() + " author", parts[1]}, source{commit.label() + " committer", parts[2]})
		in.history = append(in.history, commit)
	}
	return nil
}

func trackedPaths(args []string, staged bool) ([]string, error) {
	if staged {
		out, err := gitOutput(exec.Command("git", "diff", "--cached", "--no-ext-diff", "--name-only", "--diff-filter=ACMR", "-z"))
		if err != nil {
			return nil, err
		}
		return nonEmpty(strings.Split(string(out), "\x00")), nil
	}
	// #nosec G204 G702 -- gitOutput checks the ls-files operation and pins the selected Git path to an absolute regular file. Caller paths occupy pathspec positions after --.
	out, err := gitOutput(exec.Command("git", append([]string{"ls-files", "-z", "--"}, args...)...))
	if err != nil {
		return nil, err
	}
	paths := nonEmpty(strings.Split(string(out), "\x00"))
	if len(args) > 0 && len(paths) == 0 {
		return nil, cantRun("none of %s is tracked", strings.Join(args, " "))
	}
	return paths, nil
}

func (rep *report) scan(r publictext.Rules, path string, data []byte, rs []publictext.Rule, useHashed bool) {
	r.Scan(path, string(data), rs, useHashed, func(name, pattern string, line int, token string) {
		rep.add(name, pattern, hit{path, line, token})
	})
}

func (rep *report) print(stdout *cliout.Writer, annotate, textMode bool) int {
	total := 0
	for _, key := range rep.keys {
		name, pattern := rep.rule[key][0], rep.rule[key][1]
		found := rep.hits[key]
		total += len(found)
		if name == publictext.PrivateWordRule || name == publictext.PrivateRepoRule {
			printPrivateHits(stdout, name, found, annotate, textMode)
			continue
		}
		stdout.Printf("== %s (%d hits) /%s/\n", name, len(found), pattern)
		for _, h := range found {
			path, tok := shown(h.path), shown(h.tok)
			stdout.Printf("%s:%d:%s\n", path, h.line, tok)
			switch {
			case annotate && textMode:
				stdout.Printf("::error title=public text::%s\n", esc(fmt.Sprintf("rule %s matched %s in %s line %d", name, strconv.Quote(tok), path, h.line), false))
			case annotate:
				stdout.Printf("::error file=%s,line=%d::%s\n", esc(path, true), h.line, esc(fmt.Sprintf("public text rule %s matched %s", name, strconv.Quote(tok)), false))
			}
		}
		stdout.Println()
	}
	return total
}

func printPrivateHits(out *cliout.Writer, rule string, hits []hit, annotate, textMode bool) {
	for _, h := range hits {
		path := shown(h.path)
		out.Printf("%s:%d:%s\n", path, h.line, rule)
		switch {
		case annotate && textMode:
			out.Printf("::error title=public text::%s\n", esc(fmt.Sprintf("%s:%d:%s", path, h.line, rule), false))
		case annotate:
			out.Printf("::error file=%s,line=%d::%s\n", esc(path, true), h.line, rule)
		}
	}
}

func nonEmpty(s []string) []string {
	return slices.DeleteFunc(s, func(p string) bool { return p == "" })
}

func content(root *os.Root, path string, staged bool) ([]byte, error) {
	if staged {
		// #nosec G204 -- gitOutput checks the cat-file operation and pins the selected Git path to an absolute regular file. The index blob is a single colon-prefixed path operand after --.
		return gitOutput(exec.Command("git", "cat-file", "blob", "--", ":"+path))
	}
	info, err := root.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, unreadable(path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, readlinkErr := root.Readlink(path)
		if readlinkErr != nil {
			return nil, unreadable(path, readlinkErr)
		}
		return []byte(target), nil
	}
	if !info.Mode().IsRegular() {
		return nil, nil
	}
	data, err := root.ReadFile(path)
	if err != nil {
		return nil, unreadable(path, err)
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

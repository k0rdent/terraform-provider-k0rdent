package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Note struct {
	Type  string
	Body  string
	Issue string
}

const noChangelogLabel = "no-changelog-needed"

const (
	typeNewGuide    = "new-guide"
	typeNewFunction = "new-function"
)

var sections = []struct {
	heading string
	types   []string
}{
	{"BREAKING CHANGES", []string{"breaking-change"}},
	{"NOTES", []string{"note"}},
	{"FEATURES", []string{"new-resource", "new-data-source", "new-ephemeral", "new-list-resource", "new-action", typeNewFunction, typeNewGuide}},
	{"ENHANCEMENTS", []string{"enhancement"}},
	{"BUG FIXES", []string{"bug"}},
}

var featureLabels = map[string]string{
	"new-resource":      "New Resource",
	"new-data-source":   "New Data Source",
	"new-ephemeral":     "New Ephemeral Resource",
	"new-list-resource": "New List Resource",
	"new-action":        "New Action",
	typeNewFunction:     "New Function",
	typeNewGuide:        "New Guide",
}

func knownTypes() []string {
	var out []string
	for _, s := range sections {
		out = append(out, s.types...)
	}
	return out
}

var (
	fenceOpen  = regexp.MustCompile("^```release-note:(.*)$")
	fileName   = regexp.MustCompile(`^([0-9]+|PENDING-[a-z0-9-]+)\.txt$`)
	prNumber   = regexp.MustCompile(`^[1-9][0-9]*$`)
	functionID = `[a-z][a-z0-9_]*`
)

func parse(name, body, prefix string) ([]Note, []string) {
	issue := strings.TrimSuffix(name, ".txt")
	rules := newBodyRules(prefix)

	var notes []Note
	var problems []string
	report := func(line int, format string, args ...any) {
		problems = append(problems, fmt.Sprintf("%s:%d: %s", name, line, fmt.Sprintf(format, args...)))
	}

	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			continue
		}
		m := fenceOpen.FindStringSubmatch(line)
		if m == nil {
			report(i+1, "%q is outside a release-note block. A block opens with ```release-note:<type> at the start of a line", line)
			continue
		}
		start, typ := i+1, m[1]
		text, end, closed := blockText(lines, i+1)
		i = end
		if !closed {
			report(start, "the block is never closed with ``` on a line of its own")
			break
		}
		if !slices.Contains(knownTypes(), typ) {
			report(start, "%q isn't a release-note type. Use one of: %s", typ, strings.Join(knownTypes(), ", "))
			continue
		}
		if len(text) != 1 {
			report(start, "a block holds one note on one line, and this one has %d lines", len(text))
			continue
		}
		if problem := rules.problem(typ, text[0]); problem != "" {
			report(start, "%s", problem)
			continue
		}
		notes = append(notes, Note{Type: typ, Body: text[0], Issue: issue})
	}
	if len(notes) == 0 && len(problems) == 0 {
		problems = append(problems, name+": holds no release-note block")
	}
	return notes, problems
}

func blockText(lines []string, from int) (text []string, end int, closed bool) {
	for end = from; end < len(lines); end++ {
		if lines[end] == "```" {
			return text, end, true
		}
		if t := strings.TrimSpace(lines[end]); t != "" {
			text = append(text, t)
		}
	}
	return text, end, false
}

type bodyRules struct {
	prefix                            string
	subsystem, bareName, bareFunction *regexp.Regexp
}

func newBodyRules(prefix string) bodyRules {
	typeName := regexp.QuoteMeta(prefix) + `[a-z0-9_]+`
	return bodyRules{
		prefix: prefix,
		subsystem: regexp.MustCompile(`^(provider|(resource|data-source|ephemeral-resource|list-resource|action)/` +
			typeName + `|function/` + functionID + `): \S`),
		bareName:     regexp.MustCompile(`^` + typeName + `$`),
		bareFunction: regexp.MustCompile(`^` + functionID + `$`),
	}
}

func (r bodyRules) problem(typ, body string) string {
	switch {
	case typ == typeNewGuide:
	case typ == typeNewFunction:
		if !r.bareFunction.MatchString(body) {
			return fmt.Sprintf("a new-function block holds only the function's name, such as parse_id, and this one says %q", body)
		}
	case strings.HasPrefix(typ, "new-"):
		if !r.bareName.MatchString(body) {
			return fmt.Sprintf("a %s block holds only the type name, such as %sproject, without backticks, and this one says %q", typ, r.prefix, body)
		}
	default:
		if !r.subsystem.MatchString(body) {
			return fmt.Sprintf("a %s note starts with what it changes and a colon, such as \"resource/%sproject: \", "+
				"\"data-source/%sregions: \" or \"provider: \", and this one says %q", typ, r.prefix, r.prefix, body)
		}
	}
	return ""
}

func notAnEntry(name string) bool {
	return name == "README.md" || strings.HasPrefix(name, ".")
}

func load(dir, prefix string) ([]Note, []string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, []string{fmt.Sprintf("can't read %s: %v", dir, err)}
	}
	var notes []Note
	var problems []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || notAnEntry(name) {
			continue
		}
		if !fileName.MatchString(name) {
			problems = append(problems, fmt.Sprintf("%s: an entry is named for its pull request, such as 123.txt", name))
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // a file in the entries directory
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		n, p := parse(name, string(body), prefix)
		notes = append(notes, n...)
		problems = append(problems, p...)
	}
	return notes, problems
}

func check(dir, prefix string) []string {
	_, problems := load(dir, prefix)
	return problems
}

type change struct {
	status byte
	name   string
}

func diffChanges(repoDir, base, dir string) ([]change, error) {
	if err := exec.Command("git", "-C", repoDir, "rev-parse", "--verify", "-q", "HEAD^2").Run(); err == nil {
		if err := exec.Command("git", "-C", repoDir, "cat-file", "-e", base+"^{commit}").Run(); err != nil {
			return nil, fmt.Errorf("git diff against %s: not a commit in this repository", base)
		}
		base = "HEAD^1"
	}
	out, err := exec.Command("git", "-C", repoDir, "diff", "--name-status", "--no-renames", "-z",
		base+"...HEAD", "--", dir).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, fmt.Errorf("git diff against %s: %v: %s", base, err, strings.TrimSpace(string(exit.Stderr)))
		}
		return nil, fmt.Errorf("git diff against %s: %w", base, err)
	}
	fields := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	var changes []change
	for i := 0; i+1 < len(fields); i += 2 {
		changes = append(changes, change{status: fields[i][0], name: filepath.Base(fields[i+1])})
	}
	return changes, nil
}

func prCheck(pr string, prLabels []string, changes []change) []string {
	if !prNumber.MatchString(pr) {
		return []string{fmt.Sprintf("%q isn't a pull request number", pr)}
	}
	own := pr + ".txt"
	labelled := slices.Contains(prLabels, noChangelogLabel)
	var problems []string
	hasOwn, addsPlaceholder := false, false
	for _, c := range changes {
		switch {
		case notAnEntry(c.name):
		case c.name == own:
			hasOwn = c.status != 'D'
		case strings.HasPrefix(c.name, "PENDING-") && c.status == 'A':
			addsPlaceholder = true
			problems = append(problems, fmt.Sprintf("this pull request adds %s: rename %s to %s, now that the pull request has a number",
				c.name, c.name, own))
		case labelled:
		case c.status == 'A':
			problems = append(problems, fmt.Sprintf("this pull request adds %s, which is named for another pull request. "+
				"Its own entry is %s. Label it %s if adding it is the point", c.name, own, noChangelogLabel))
		default:
			problems = append(problems, fmt.Sprintf("this pull request changes %s, another pull request's entry. "+
				"Label it %s if changing it is the point", c.name, noChangelogLabel))
		}
	}
	if !hasOwn && !addsPlaceholder && !labelled {
		problems = append(problems, fmt.Sprintf("this pull request adds no .changelog/%s. Add one as .changelog/README.md "+
			"describes, or, for a change no configuration can see, label the pull request %s", own, noChangelogLabel))
	}
	return problems
}

func labels(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	var out []string
	if strings.HasPrefix(s, "[") && json.Unmarshal([]byte(s), &out) == nil {
		return out
	}
	for _, l := range strings.Split(s, ",") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

func providerFirst(a, b string) int {
	pa, pb := strings.HasPrefix(a, "* provider: "), strings.HasPrefix(b, "* provider: ")
	if pa != pb {
		if pa {
			return -1
		}
		return 1
	}
	return strings.Compare(a, b)
}

func render(notes []Note, version, date, repo string) string {
	when := "Unreleased"
	if d, err := time.Parse(time.DateOnly, date); err == nil {
		when = d.Format("January 2, 2006")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "## %s (%s)\n", version, when)
	if len(notes) == 0 {
		b.WriteString("\nNo changes recorded in .changelog/ yet.\n")
		return b.String()
	}
	for _, s := range sections {
		var lines []string
		for _, n := range notes {
			if slices.Contains(s.types, n.Type) {
				lines = append(lines, line(n, repo))
			}
		}
		if len(lines) == 0 {
			continue
		}
		slices.SortStableFunc(lines, providerFirst)
		fmt.Fprintf(&b, "\n%s:\n\n%s\n", s.heading, strings.Join(lines, "\n"))
	}
	return b.String()
}

func line(n Note, repo string) string {
	ref := " (" + n.Issue + ")"
	if _, err := strconv.Atoi(n.Issue); err == nil {
		ref = fmt.Sprintf(" ([#%s](%s/pull/%s))", n.Issue, repo, n.Issue)
	}
	switch label := featureLabels[n.Type]; {
	case n.Type == typeNewGuide:
		return "* **" + label + ":** " + n.Body + ref
	case label != "":
		return "* **" + label + ":** `" + n.Body + "`" + ref
	}
	return "* " + n.Body + ref
}

func main() {
	var (
		dir     = flag.String("dir", ".changelog", "the directory of entries")
		prefix  = flag.String("prefix", "", "the provider's type prefix, which the Makefile gives as $(PROVIDER_NAME)_")
		doCheck = flag.Bool("check", false, "validate every entry, and the pull request's own when -pr is set")
		pr      = flag.String("pr", os.Getenv("CHANGELOG_PR"), "the pull request number (default $CHANGELOG_PR)")
		base    = flag.String("base", os.Getenv("CHANGELOG_BASE"), "the commit the pull request is based on (default $CHANGELOG_BASE)")
		labelsF = flag.String("labels", os.Getenv("CHANGELOG_LABELS"), "the pull request's labels, a JSON array or a comma-separated list (default $CHANGELOG_LABELS)")
		version = flag.String("version", "", "the version heading to render, such as 0.2.0")
		date    = flag.String("date", "", "the release date, YYYY-MM-DD. Without one the section is headed (Unreleased)")
		repo    = flag.String("repo", "", "the repository URL pull request links go to")
	)
	flag.Parse()
	if *prefix == "" {
		fail("-prefix is required")
	}

	if *doCheck {
		problems := check(*dir, *prefix)
		pull := strings.TrimSpace(*pr)
		if pull != "" {
			if strings.TrimSpace(*base) == "" {
				fail("CHANGELOG_PR needs CHANGELOG_BASE, the commit the pull request is based on, to tell what it changed")
			}
			changes, err := diffChanges(".", strings.TrimSpace(*base), *dir)
			if err != nil {
				fail(err.Error())
			}
			problems = append(problems, prCheck(pull, labels(*labelsF), changes)...)
		}
		failOn(problems, fmt.Sprintf("%d problem(s)", len(problems)))
		notes, _ := load(*dir, *prefix)
		fmt.Printf("changelog: %d note(s) in %s, all well formed\n", len(notes), *dir)
		return
	}

	if *version == "" || *repo == "" {
		fail("-version and -repo are required to render")
	}
	if *date != "" {
		if _, err := time.Parse(time.DateOnly, *date); err != nil {
			fail(fmt.Sprintf("-date %q isn't YYYY-MM-DD", *date))
		}
	}
	notes, problems := load(*dir, *prefix)
	failOn(problems, "fix the entries before rendering them")
	fmt.Print(render(notes, *version, *date, *repo))
}

func fail(msg string) {
	say(msg)
	os.Exit(1)
}

func failOn(problems []string, msg string) {
	for _, p := range problems {
		say(p)
	}
	if len(problems) > 0 {
		fail(msg)
	}
}

func say(msg string) { fmt.Fprintln(os.Stderr, "changelog: "+msg) }

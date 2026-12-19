package repocheck

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The release tag check reads main, the release branch and the tag from what
// its checkout fetched, with no token left behind. The dispatch can't run
// before a release, so ci.yml's release-checkout job runs the same checkout on
// every pull request and asserts what the step relies on. That proves nothing
// unless the two checkouts stay the same.
const (
	releaseCheckoutDispatch    = "release-dispatch.yml"
	releaseCheckoutDispatchJob = "validate-release-tag"
	releaseCheckoutCI          = "ci.yml"
	releaseCheckoutCIJob       = "release-checkout"
)

type checkoutStep struct {
	Uses string
	With map[string]any
}

// jobCheckout returns the first actions/checkout step of a job.
func jobCheckout(workflow, job string) (checkoutStep, error) {
	var doc struct {
		Jobs map[string]struct {
			Steps []struct {
				Uses string         `yaml:"uses"`
				With map[string]any `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(workflow), &doc); err != nil {
		return checkoutStep{}, fmt.Errorf("parse: %w", err)
	}
	j, ok := doc.Jobs[job]
	if !ok {
		return checkoutStep{}, fmt.Errorf("no job %s", job)
	}
	for _, s := range j.Steps {
		if strings.HasPrefix(s.Uses, "actions/checkout@") {
			return checkoutStep{Uses: s.Uses, With: s.With}, nil
		}
	}
	return checkoutStep{}, fmt.Errorf("job %s has no actions/checkout step", job)
}

func validateReleaseCheckout(workflows map[string]string) error {
	dispatch, err := jobCheckout(workflows[releaseCheckoutDispatch], releaseCheckoutDispatchJob)
	if err != nil {
		return fmt.Errorf("%s: %w", releaseCheckoutDispatch, err)
	}
	ci, err := jobCheckout(workflows[releaseCheckoutCI], releaseCheckoutCIJob)
	if err != nil {
		return fmt.Errorf("%s: %w, so nothing proves the release checkout on a pull request", releaseCheckoutCI, err)
	}
	if fmt.Sprint(dispatch.With["persist-credentials"]) != "false" {
		return fmt.Errorf("%s %s: the checkout keeps its token; set persist-credentials: false", releaseCheckoutDispatch, releaseCheckoutDispatchJob)
	}
	if fmt.Sprint(dispatch.With["fetch-depth"]) != "0" {
		return fmt.Errorf("%s %s: the checkout needs fetch-depth: 0 to fetch every branch and tag", releaseCheckoutDispatch, releaseCheckoutDispatchJob)
	}
	if dispatch.Uses != ci.Uses || !reflect.DeepEqual(dispatch.With, ci.With) {
		return fmt.Errorf("%s %s's checkout (%s %v) differs from %s %s's (%s %v); change both together",
			releaseCheckoutDispatch, releaseCheckoutDispatchJob, dispatch.Uses, dispatch.With,
			releaseCheckoutCI, releaseCheckoutCIJob, ci.Uses, ci.With)
	}
	return nil
}

func releaseCheckoutWorkflows(t *testing.T) map[string]string {
	t.Helper()
	workflows, err := workflowSources(filepath.Join("..", "..", ".github", "workflows"))
	if err != nil {
		t.Fatal(err)
	}
	return workflows
}

func TestTheReleaseCheckoutIsProvenOnPullRequests(t *testing.T) {
	if err := validateReleaseCheckout(releaseCheckoutWorkflows(t)); err != nil {
		t.Fatal(err)
	}
}

type releaseShellCommand struct {
	line  int
	words []string
}

func releaseShellWords(line string) []string {
	var words []string
	var word strings.Builder
	inWord := false
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		if quote != 0 {
			quote, i = releaseShellQuotedByte(line, i, quote, &word)
			continue
		}
		switch {
		case strings.ContainsRune("'\"", rune(c)):
			quote = c
			inWord = true
		case c == '\\':
			inWord = true
			if i+1 < len(line) {
				i++
				word.WriteByte(line[i])
			}
		case c == '#' && !inWord:
			return words
		case strings.ContainsRune(" \t\r", rune(c)):
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
		default:
			word.WriteByte(c)
			inWord = true
		}
	}
	return append(words, releaseShellCurrentWord(&word, inWord)...)
}

func releaseShellCurrentWord(word *strings.Builder, inWord bool) []string {
	if !inWord {
		return nil
	}
	return []string{word.String()}
}

func releaseShellQuotedByte(line string, i int, quote byte, word *strings.Builder) (byte, int) {
	if line[i] == quote {
		return 0, i
	}
	if line[i] == '\\' && quote == '"' && i+1 < len(line) {
		i++
	}
	word.WriteByte(line[i])
	return quote, i
}

func releaseShellCommands(markdown string) []releaseShellCommand {
	lines := strings.Split(markdown, "\n")
	var commands []releaseShellCommand
	inFence := false
	for i := 0; i < len(lines); i++ {
		lineNumber := i + 1
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "```") {
			inFence = !inFence
			continue
		}
		if !inFence {
			continue
		}
		line := lines[i]
		for strings.HasSuffix(line, `\`) && i+1 < len(lines) {
			line = strings.TrimSuffix(line, `\`) + lines[i+1]
			i++
		}
		words := releaseShellWords(line)
		start := 0
		appendCommand := func(end int) {
			if start < end {
				commands = append(commands, releaseShellCommand{line: lineNumber, words: words[start:end]})
			}
		}
		for j, word := range words {
			switch word {
			case "&&", "||", ";", "|":
				appendCommand(j)
				start = j + 1
			}
		}
		appendCommand(len(words))
	}
	return commands
}

func isReleaseDispatch(words []string) bool {
	return len(words) >= 4 && words[0] == "gh" && words[1] == "workflow" && words[2] == "run" &&
		filepath.Base(words[3]) == releaseCheckoutDispatch
}

func releaseDispatchInputs(words []string) map[string]string {
	passed := make(map[string]string)
	for i := 4; i < len(words); i++ {
		var argument string
		switch {
		case words[i] == "-f" || words[i] == "-F" || words[i] == "--field" || words[i] == "--raw-field":
			if i+1 == len(words) {
				continue
			}
			i++
			argument = words[i]
		case strings.HasPrefix(words[i], "--field="):
			argument = strings.TrimPrefix(words[i], "--field=")
		default:
			continue
		}
		name, value, ok := strings.Cut(argument, "=")
		if ok && name != "" {
			passed[name] = value
		}
	}
	return passed
}

func validateReleaseDispatchDocumentation(markdown string, required []string) error {
	found := false
	for _, command := range releaseShellCommands(markdown) {
		if !isReleaseDispatch(command.words) {
			continue
		}
		found = true
		passed := releaseDispatchInputs(command.words)
		for _, name := range required {
			if value, ok := passed[name]; !ok || value == "" {
				return fmt.Errorf("RELEASE.md:%d: dispatch %q doesn't pass a nonempty value for required input %q", command.line, strings.Join(command.words, " "), name)
			}
		}
	}
	if !found {
		return fmt.Errorf("RELEASE.md has no gh workflow run %s command in a fenced code block", releaseCheckoutDispatch)
	}
	return nil
}

func TestReleaseShellWords(t *testing.T) {
	cases := []struct {
		name, line string
		want       []string
	}{
		{"double quotes", `gh workflow run "release-dispatch.yml"`, []string{"gh", "workflow", "run", "release-dispatch.yml"}},
		{"single quotes and empty words", `'gh' workflow '' ""`, []string{"gh", "workflow", "", ""}},
		{"backslash escapes", `gh\ workflow run release-dispatch.yml proof\#commit`, []string{"gh workflow", "run", "release-dispatch.yml", "proof#commit"}},
		{"double quoted backslashes", `"proof\"commit" "signed\\commit"`, []string{`proof"commit`, `signed\commit`}},
		{"comment starts a word", `gh workflow run release-dispatch.yml # -f proof_commit=ignored`, []string{"gh", "workflow", "run", "release-dispatch.yml"}},
		{"hash inside a word", `-f tag=v1#rc`, []string{"-f", "tag=v1#rc"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := releaseShellWords(c.line); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("releaseShellWords(%q) = %#v, want %#v", c.line, got, c.want)
			}
		})
	}
}

func TestReleaseDispatchMatcher(t *testing.T) {
	const validDispatch = "```sh\ngh workflow run release-dispatch.yml -f tag=v1 -f proof_commit=abc\n```\n"
	cases := []struct {
		name, markdown string
		wantErr        bool
	}{
		{"short fields", validDispatch, false},
		{"empty proof commit", "```sh\ngh workflow run release-dispatch.yml -f tag=v1 -f proof_commit=\"\"\n```\n", true},
		{"short raw fields and a quoted workflow", "```sh\ngh workflow run \"release-dispatch.yml\" -F tag=v1 -F proof_commit=abc\n```\n", false},
		{"long fields in a bash fence", "```bash\ngh workflow run release-dispatch.yml --field tag=v1 --field proof_commit=abc\n```\n", false},
		{"long raw fields in a shell fence", "```shell\ngh workflow run release-dispatch.yml --raw-field tag=v1 --raw-field proof_commit=abc\n```\n", false},
		{"equals fields in a console fence", "```console\ngh workflow run release-dispatch.yml --field=tag=v1 --field=proof_commit=abc\n```\n", false},
		{"continued path in an unlabeled fence", "```\ngh workflow run .github/workflows/release-dispatch.yml \\\n  --ref main -f tag=v1 -f proof_commit=abc\n```\n", false},
		{"no dispatch", "```sh\ngit status\n```\n", true},
		{"dispatch outside a fence", "gh workflow run release-dispatch.yml -f tag=v1 -f proof_commit=abc\n", true},
		{"bash fence missing an input", validDispatch + "```bash\ngh workflow run release-dispatch.yml -f tag=v1\n```\n", true},
		{"shell fence missing an input", validDispatch + "```shell\ngh workflow run release-dispatch.yml -f tag=v1\n```\n", true},
		{"console fence missing an input", validDispatch + "```console\ngh workflow run release-dispatch.yml -f tag=v1\n```\n", true},
		{"unlabeled fence missing an input", validDispatch + "```\ngh workflow run release-dispatch.yml -f tag=v1\n```\n", true},
		{"quoted workflow missing an input", validDispatch + "```sh\ngh workflow run \"release-dispatch.yml\" -f tag=v1\n```\n", true},
		{"commented field", "```sh\ngh workflow run release-dispatch.yml -f tag=v1 # -f proof_commit=abc\n```\n", true},
		{"continued dispatch missing an input", "```sh\ngh workflow run release-dispatch.yml --ref main \\\n  -f tag=v1\n```\n", true},
		{"and separator", "```sh\ngh workflow run release-dispatch.yml -f tag=v1 -f proof_commit=abc && gh workflow run release-dispatch.yml -f tag=v1\n```\n", true},
		{"or separator", "```sh\ngh workflow run release-dispatch.yml -f tag=v1 -f proof_commit=abc || gh workflow run release-dispatch.yml -f tag=v1\n```\n", true},
		{"semicolon separator", "```sh\ngh workflow run release-dispatch.yml -f tag=v1 -f proof_commit=abc ; gh workflow run release-dispatch.yml -f tag=v1\n```\n", true},
		{"pipe separator", "```sh\ngh workflow run release-dispatch.yml -f tag=v1 -f proof_commit=abc | gh workflow run release-dispatch.yml -f tag=v1\n```\n", true},
		{"line separator", "```sh\ngh workflow run release-dispatch.yml -f tag=v1 -f proof_commit=abc\ngh workflow run release-dispatch.yml -f tag=v1\n```\n", true},
	}
	required := []string{"tag", "proof_commit"}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateReleaseDispatchDocumentation(c.markdown, required)
			if (err != nil) != c.wantErr {
				t.Fatalf("validateReleaseDispatchDocumentation() error = %v, want error %t", err, c.wantErr)
			}
		})
	}
}

// The documented dispatch has to track the workflow's required inputs. A new
// input otherwise fails only after a maintainer starts a release.
func TestReleaseDispatchDocumentsEveryRequiredInput(t *testing.T) {
	workflow := releaseCheckoutWorkflows(t)[releaseCheckoutDispatch]
	var doc struct {
		On struct {
			WorkflowDispatch struct {
				Inputs map[string]struct {
					Required bool `yaml:"required"`
				} `yaml:"inputs"`
			} `yaml:"workflow_dispatch"`
		} `yaml:"on"`
	}
	if err := yaml.Unmarshal([]byte(workflow), &doc); err != nil {
		t.Fatalf("parse %s: %v", releaseCheckoutDispatch, err)
	}
	required := make([]string, 0, len(doc.On.WorkflowDispatch.Inputs))
	for name, input := range doc.On.WorkflowDispatch.Inputs {
		if input.Required {
			required = append(required, name)
		}
	}
	sort.Strings(required)

	for _, name := range []string{"RELEASE.md", "docs/release-signing.md"} {
		raw, err := os.ReadFile(filepath.Join(repoRoot(t), name))
		if err != nil {
			t.Fatal(err)
		}
		if err := validateReleaseDispatchDocumentation(string(raw), required); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestTheReleaseCheckoutGuardRefusesDrift(t *testing.T) {
	cases := []struct {
		name, file, old, new, want string
	}{
		{"dispatch keeps its token", releaseCheckoutDispatch,
			"          fetch-depth: 0\n          persist-credentials: false\n", "          fetch-depth: 0\n", "keeps its token"},
		{"dispatch fetches shallow", releaseCheckoutDispatch,
			"          ref: main\n          fetch-depth: 0\n", "          ref: main\n          fetch-depth: 1\n", "fetch-depth: 0"},
		{"ci fetches shallow", releaseCheckoutCI,
			"          ref: main\n          fetch-depth: 0\n          persist-credentials: false\n      - name: the checkout holds",
			"          ref: main\n          fetch-depth: 1\n          persist-credentials: false\n      - name: the checkout holds", "change both together"},
		{"ci checks out another ref", releaseCheckoutCI,
			"          ref: main\n          fetch-depth: 0\n          persist-credentials: false\n      - name: the checkout holds",
			"          fetch-depth: 0\n          persist-credentials: false\n      - name: the checkout holds", "change both together"},
		{"ci pins another checkout", releaseCheckoutCI,
			"      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1  # v7.0.1\n        with:\n          ref: main\n          fetch-depth: 0\n          persist-credentials: false\n      - name: the checkout holds",
			"      - uses: actions/checkout@0000000000000000000000000000000000000000  # v7.0.1\n        with:\n          ref: main\n          fetch-depth: 0\n          persist-credentials: false\n      - name: the checkout holds", "change both together"},
		{"ci job removed", releaseCheckoutCI, "  release-checkout:\n", "  renamed-checkout:\n", "nothing proves the release checkout"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			workflows := releaseCheckoutWorkflows(t)
			if !strings.Contains(workflows[c.file], c.old) {
				t.Fatalf("%s no longer holds the text this case edits", c.file)
			}
			workflows[c.file] = strings.Replace(workflows[c.file], c.old, c.new, 1)
			err := validateReleaseCheckout(workflows)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want an error containing %q, got %v", c.want, err)
			}
		})
	}
}

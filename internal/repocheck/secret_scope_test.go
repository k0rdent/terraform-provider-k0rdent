package repocheck

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const secretJobsFile = "ci/secret-jobs.tsv"

const secretScopeHelp = `SECURITY.md's "Secrets in CI" says how to add a secret`

// secretJob is one line of ci/secret-jobs.tsv: a job allowed to read the
// secrets it names, other than GITHUB_TOKEN.
type secretJob struct {
	workflow, job, environment, reason string
	secrets                            []string
	line                               int
}

// secretRead is one place a job, a workflow or an action reaches the secrets
// context. name is set for secrets.NAME and secrets['NAME']. wholesale is
// set for toJSON(secrets) and a computed key.
type secretRead struct {
	name      string
	wholesale string
}

// secretScopeProblems refuses a secret that a compromised dependency or
// Action in a pull request, push or scheduled job could read. Reads of stored
// secrets are limited to the jobs in ci/secret-jobs.tsv, and only to
// the secrets their line names. Each runs in the environment its line names,
// in a dispatch-only workflow. No job passes or reads every
// secret at once, and no line or secret name outlives the read it allows.
func secretScopeProblems(root string) []string {
	var problems []string
	report := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	listed := readSecretJobs(filepath.Join(root, secretJobsFile), report)
	w, err := readWorkflows(root)
	if err != nil {
		return append(problems, err.Error())
	}
	reading := map[[2]string]bool{}
	for _, f := range w.files {
		rel := w.rel(f)
		top := secretWorkflowMapping(rel, w.text[f], report)
		if top == nil {
			continue
		}
		if strings.Contains(rel, ".github/actions/") {
			reportActionSecrets(rel, top, report)
			continue
		}
		for _, job := range workflowSecretScope(rel, w.text[f], top, listed, report) {
			reading[job] = true
		}
	}
	for _, entry := range listed {
		if !reading[[2]string{entry.workflow, entry.job}] {
			report("%s:%d lists %s job %s, which doesn't read a secret other than GITHUB_TOKEN. Remove the line", secretJobsFile, entry.line, entry.workflow, entry.job)
		}
	}
	return problems
}

func secretWorkflowMapping(rel, text string, report reportFunc) *yaml.Node {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		report("%s: can't parse: %v", rel, err)
		return nil
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		report("%s isn't a YAML mapping", rel)
		return nil
	}
	return doc.Content[0]
}

func reportActionSecrets(rel string, top *yaml.Node, report reportFunc) {
	for _, r := range secretReads(top) {
		report("%s reads %s. An action can't be listed in %s: pass the secret in as an input from a listed job. %s", rel, r, secretJobsFile, secretScopeHelp)
	}
}

// workflowSecretScope checks one workflow and returns the listed jobs in it
// that read a secret.
func workflowSecretScope(rel, text string, top *yaml.Node, listed map[[2]string]secretJob, report reportFunc) [][2]string {
	name := filepath.Base(rel)
	var jobs *yaml.Node
	for i := 0; i+1 < len(top.Content); i += 2 {
		if top.Content[i].Value == "jobs" {
			jobs = top.Content[i+1]
			continue
		}
		for _, r := range secretReads(top.Content[i+1]) {
			report("%s reads %s in its top-level %s, which every job gets. Move it into the one job that needs it. %s", rel, r, top.Content[i].Value, secretScopeHelp)
		}
	}
	if jobs == nil || jobs.Kind != yaml.MappingNode {
		report("%s has no jobs mapping this check can read", rel)
		return nil
	}
	var reading [][2]string
	for i := 0; i+1 < len(jobs.Content); i += 2 {
		id, body := jobs.Content[i].Value, jobs.Content[i+1]
		named := jobSecrets(rel, id, body, report)
		if len(named) == 0 {
			continue
		}
		entry, ok := listed[[2]string{name, id}]
		if !ok {
			report("%s job %s reads secrets.%s, and only GITHUB_TOKEN is allowed in a job %s doesn't list. Give the secret its own environment and one dispatch-only job, then list that job. %s", rel, id, strings.Join(named, ", secrets."), secretJobsFile, secretScopeHelp)
			continue
		}
		reading = append(reading, [2]string{name, id})
		secretJobNames(rel, id, named, entry, report)
		secretJobEnvironment(rel, id, body, entry, report)
		secretJobTriggers(rel, id, text, report)
	}
	return reading
}

func jobSecrets(rel, id string, body *yaml.Node, report reportFunc) []string {
	var named []string
	if inheritsReusableWorkflowSecrets(body) {
		report("%s job %s passes every secret with `secrets: inherit`. Name each secret it needs, as secrets.NAME, in a job listed in %s. %s", rel, id, secretJobsFile, secretScopeHelp)
	}
	for _, r := range secretReads(body) {
		if r.wholesale != "" {
			report("%s job %s %s. Name each secret it needs, as secrets.NAME, in a job listed in %s. %s", rel, id, r.wholesale, secretJobsFile, secretScopeHelp)
		} else if !slices.Contains(named, strings.ToUpper(r.name)) {
			named = append(named, strings.ToUpper(r.name))
		}
	}
	return named
}

// secretJobNames holds a listed job to the secrets its line names: no more,
// and no name it no longer reads.
func secretJobNames(rel, id string, named []string, entry secretJob, report reportFunc) {
	for _, n := range named {
		if !slices.Contains(entry.secrets, n) {
			report("%s job %s reads secrets.%s, which %s:%d doesn't name. Add it to that line's secrets column only if this job needs it, in its own environment. %s", rel, id, n, secretJobsFile, entry.line, secretScopeHelp)
		}
	}
	for _, n := range entry.secrets {
		if !slices.Contains(named, n) {
			report("%s:%d names %s for %s job %s, which doesn't read it any more. Remove the name", secretJobsFile, entry.line, n, rel, id)
		}
	}
}

func secretJobEnvironment(rel, id string, body *yaml.Node, entry secretJob, report reportFunc) {
	env, ok := jobEnvironment(body)
	switch {
	case !ok:
		report("%s job %s reads secrets but has no environment. Set `environment: %s`, which needs a reviewer, as %s:%d says. %s", rel, id, entry.environment, secretJobsFile, entry.line, secretScopeHelp)
	case strings.Contains(env, "${{"):
		report("%s job %s runs in environment %q, which is a computed environment. Use a literal environment name so dispatch inputs can't select where secrets run", rel, id, env)
	case env != entry.environment:
		report("%s job %s runs in environment %q, and %s:%d says %q. A listed job runs only in its own environment", rel, id, env, secretJobsFile, entry.line, entry.environment)
	}
}

func secretJobTriggers(rel, id, text string, report reportFunc) {
	triggers, err := workflowTriggers(text)
	if err != nil {
		report("%s: %v", rel, err)
		return
	}
	for _, trigger := range triggers {
		if trigger != "workflow_dispatch" {
			report("%s runs on %s and holds job %s, which reads secrets. A workflow with a listed job runs on workflow_dispatch alone, so no pull request, push or schedule can start it", rel, trigger, id)
		}
	}
}

// jobEnvironment is a job's environment name, from `environment: name` or
// `environment: {name: ...}`.
func jobEnvironment(body *yaml.Node) (string, bool) {
	env := mappingValue(body, "environment")
	if env == nil {
		return "", false
	}
	if env.Kind == yaml.MappingNode {
		env = mappingValue(env, "name")
	}
	if env == nil || env.Kind != yaml.ScalarNode || env.Value == "" {
		return "", false
	}
	return env.Value, true
}

func mappingValue(node *yaml.Node, key string) *yaml.Node {
	node = resolveYAMLAlias(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return resolveYAMLAlias(node.Content[i+1])
		}
	}
	return nil
}

func inheritsReusableWorkflowSecrets(body *yaml.Node) bool {
	if mappingValue(body, "uses") == nil {
		return false
	}
	secrets := mappingValue(body, "secrets")
	return secrets != nil && secrets.Kind == yaml.ScalarNode && strings.EqualFold(strings.TrimSpace(secrets.Value), "inherit")
}

// secretReads walks every value under node, through aliases, for reads of
// the secrets context other than GITHUB_TOKEN. An if: is an expression with
// or without ${{ }}, so it's read either way. Reusable workflow inheritance
// is checked separately at the job level.
func secretReads(node *yaml.Node) []secretRead {
	var reads []secretRead
	seen := map[*yaml.Node]bool{}
	var walk func(n *yaml.Node, key string)
	walk = func(n *yaml.Node, key string) {
		if n == nil || seen[n] {
			return
		}
		seen[n] = true
		switch n.Kind {
		case yaml.AliasNode:
			walk(n.Alias, key)
		case yaml.ScalarNode:
			text := n.Value
			if key == "if" && !strings.Contains(text, "${{") {
				text = "${{ " + text + " }}"
			}
			reads = append(reads, expressionSecretReads(text)...)
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				walk(n.Content[i], "")
				walk(n.Content[i+1], n.Content[i].Value)
			}
		default:
			for _, c := range n.Content {
				walk(c, "")
			}
		}
	}
	walk(node, "")
	return reads
}

func expressionSecretReads(text string) []secretRead {
	var reads []secretRead
	for _, ref := range workflowSecretReferences(text) {
		switch {
		case ref.Dynamic:
			reads = append(reads, secretRead{wholesale: "reads secrets as a whole or by a computed key, as toJSON(secrets) or secrets[expression] do"})
		case !strings.EqualFold(ref.Name, "GITHUB_TOKEN"):
			reads = append(reads, secretRead{name: ref.Name})
		}
	}
	return reads
}

func (r secretRead) String() string {
	if r.wholesale != "" {
		return "every secret"
	}
	return "secrets." + r.name
}

// readSecretJobs reads ci/secret-jobs.tsv. A line starting with # is a
// comment.
func readSecretJobs(path string, report reportFunc) map[[2]string]secretJob {
	listed := map[[2]string]secretJob{}
	raw, err := os.ReadFile(path)
	if err != nil {
		report("read %s: %v. It lists the jobs that may read a secret other than GITHUB_TOKEN", secretJobsFile, err)
		return listed
	}
	for i, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 5 || slices.ContainsFunc(fields, func(f string) bool { return strings.TrimSpace(f) == "" }) {
			report("%s:%d needs five tab-separated columns, none empty: workflow file, job, environment, the secrets it reads and a plain-sentence reason", secretJobsFile, i+1)
			continue
		}
		if strings.Contains(fields[2], "${{") {
			report("%s:%d has computed environment %q. Use a literal environment name so the allowlist fixes where secrets run", secretJobsFile, i+1, fields[2])
			continue
		}
		secrets, ok := secretNames(fields[3])
		if !ok {
			report("%s:%d's secrets column needs comma-separated secret names, each once, and not GITHUB_TOKEN: %q", secretJobsFile, i+1, fields[3])
			continue
		}
		key := [2]string{fields[0], fields[1]}
		if prior, dup := listed[key]; dup {
			report("%s:%d lists %s job %s again, after line %d. Keep one line", secretJobsFile, i+1, fields[0], fields[1], prior.line)
			continue
		}
		listed[key] = secretJob{workflow: fields[0], job: fields[1], environment: fields[2], secrets: secrets, reason: fields[4], line: i + 1}
	}
	return listed
}

// secretNames reads a secrets column: names split by commas, upper-cased,
// since GitHub reads them without regard to case.
func secretNames(column string) ([]string, bool) {
	var names []string
	for _, n := range strings.Split(column, ",") {
		n = strings.ToUpper(strings.TrimSpace(n))
		if n == "" || n == "GITHUB_TOKEN" || slices.Contains(names, n) || strings.ContainsAny(n, " \t") {
			return nil, false
		}
		names = append(names, n)
	}
	return names, true
}

func TestSecretScopePassesThisRepository(t *testing.T) {
	t.Parallel()
	if problems := secretScopeProblems(repoRoot(t)); len(problems) > 0 {
		t.Fatalf("secret scope: %d problem(s):\n%s", len(problems), strings.Join(problems, "\n"))
	}
}

// Each case plants one thing the check refuses in a copy of .github and
// ci/secret-jobs.tsv. A gate that passes everything looks the same as one
// that works until the day it's needed.
func TestSecretScopeRefuses(t *testing.T) {
	t.Parallel()
	const (
		ci      = "workflows/ci.yml"
		check   = "workflows/release-signing-check.yml"
		list    = "../" + secretJobsFile
		listEnd = `\z`
		ghToken = `GH_TOKEN: \$\{\{ secrets\.GITHUB_TOKEN \}\}`
	)
	for _, c := range []struct {
		name  string
		edits []workflowEdit
		want  string
	}{
		{"an unlisted job reads a secret", []workflowEdit{{ci, ghToken, "GH_TOKEN: $${{ secrets.NPM_TOKEN }}"}}, "reads secrets.NPM_TOKEN, and only GITHUB_TOKEN is allowed"},
		{"a secret by a quoted key", []workflowEdit{{ci, ghToken, "GH_TOKEN: $${{ secrets['NPM_TOKEN'] }}"}}, "reads secrets.NPM_TOKEN, and only GITHUB_TOKEN is allowed"},
		// The bare if is a parser-only case. GitHub forbids secrets in step if conditions.
		{"a secret in a step's bare if", []workflowEdit{{ci, `(\n(\s+)- name: lint the workflows\n)`, "${1}${2}  if: secrets.NPM_TOKEN != ''\n"}}, "reads secrets.NPM_TOKEN"},
		{"toJSON(secrets)", []workflowEdit{{ci, ghToken, "GH_TOKEN: $${{ toJSON(secrets) }}"}}, "reads secrets as a whole or by a computed key"},
		{"a computed key", []workflowEdit{{ci, ghToken, "GH_TOKEN: $${{ secrets[format('{0}_TOKEN', 'NPM')] }}"}}, "reads secrets as a whole or by a computed key"},
		{"secrets: inherit", []workflowEdit{
			{ci, listEnd, "  sneaky:\n    uses: ./.github/workflows/release.yml\n    secrets: inherit\n"},
			{"workflows/release.yml", `workflow_dispatch:`, "workflow_call:"},
		}, "job sneaky passes every secret with `secrets: inherit`"},
		{"secrets: inherit through an alias", []workflowEdit{
			{ci, `\non:\n`, "\nrun-name: &inherit inherit\non:\n"},
			{ci, listEnd, "  sneaky:\n    uses: ./.github/workflows/release.yml\n    secrets: *inherit\n"},
			{"workflows/release.yml", `workflow_dispatch:`, "workflow_call:"},
		}, "job sneaky passes every secret with `secrets: inherit`"},
		{"a secret in the workflow's env", []workflowEdit{{ci, `(\nenv:\n)`, "${1}  NPM: $${{ secrets.NPM_TOKEN }}\n"}}, "reads secrets.NPM_TOKEN in its top-level env, which every job gets"},
		{"the private word list in the job env", []workflowEdit{{ci, `(\n  public-text:\n)`, "${1}    env:\n      PUBLIC_TEXT_PRIVATE_WORDS: $${{ secrets.PUBLIC_TEXT_PRIVATE_WORDS }}\n"}}, "job public-text reads secrets.PUBLIC_TEXT_PRIVATE_WORDS"},
		{"the private word list in the tree scan step", []workflowEdit{{ci, `(\n          DOCS_STYLE_BASE: [^\n]+\n)(        run: make public-text-check\n)`, "${1}          PUBLIC_TEXT_PRIVATE_WORDS: $${{ secrets.PUBLIC_TEXT_PRIVATE_WORDS }}\n${2}"}}, "job public-text reads secrets.PUBLIC_TEXT_PRIVATE_WORDS"},
		{"the private word list in the pull request text step", []workflowEdit{{"workflows/pr-text.yml", `(\n      - name: no text that isn't for a public repository\n)`, "${1}        env:\n          PUBLIC_TEXT_PRIVATE_WORDS: $${{ secrets.PUBLIC_TEXT_PRIVATE_WORDS }}\n"}}, "job pr-text reads secrets.PUBLIC_TEXT_PRIVATE_WORDS"},
		// The key's env in the listed job anchored, and an unlisted job
		// after it given that env by alias.
		{"a listed job's secrets aliased into another job", []workflowEdit{
			{check, `(\n\s+)env:(\n\s+GPG_PRIVATE_KEY:)`, "${1}env: &signing${2}"},
			{check, listEnd, "  leak:\n    runs-on: ubuntu-latest\n    steps:\n      - env: *signing\n        run: env\n"},
		}, "job leak reads secrets.TERRAFORM_PROVIDER_GPG_PRIVATE_KEY"},
		{"a listed job with no environment", []workflowEdit{{check, `\n    environment: release-signing\n`, "\n"}}, "job check-signing-key reads secrets but has no environment"},
		{"a listed job in another environment", []workflowEdit{{check, `environment: release-signing`, "environment: release"}}, `runs in environment "release", and ci/secret-jobs.tsv:5 says "release-signing"`},
		{"a listed job in a computed environment", []workflowEdit{
			{check, `\non:\n  workflow_dispatch:\n`, "\non:\n  workflow_dispatch:\n    inputs:\n      environment:\n        required: true\n        type: environment\n"},
			{check, `environment: release-signing`, "environment: $${{ inputs.environment }}"},
		}, `runs in environment "${{ inputs.environment }}"`},
		{"a listed job in another environment by name", []workflowEdit{{check, `environment: release-signing`, "environment:\n      name: release\n      url: https://example.com"}}, `runs in environment "release"`},
		{"the same computed environment in the job and allowlist", []workflowEdit{
			{check, `\non:\n  workflow_dispatch:\n`, "\non:\n  workflow_dispatch:\n    inputs:\n      environment:\n        required: true\n        type: environment\n"},
			{check, `environment: release-signing`, "environment: $${{ inputs.environment }}"},
			{list, `(release-signing-check\.yml\tcheck-signing-key\t)release-signing`, "${1}$${{ inputs.environment }}"},
		}, "computed environment"},
		{"a pull_request trigger", []workflowEdit{{check, `(\non:\n  workflow_dispatch:\n)`, "${1}  pull_request:\n"}}, "runs on pull_request and holds job check-signing-key"},
		{"a pull_request_target trigger", []workflowEdit{{check, `(\non:\n  workflow_dispatch:\n)`, "${1}  pull_request_target:\n"}}, "runs on pull_request_target and holds job check-signing-key"},
		{"a push trigger", []workflowEdit{{check, `(\non:\n  workflow_dispatch:\n)`, "${1}  push:\n    branches: [main]\n"}}, "runs on push and holds job check-signing-key"},
		{"a schedule trigger", []workflowEdit{{check, `(\non:\n  workflow_dispatch:\n)`, "${1}  schedule:\n    - cron: '0 6 * * 1'\n"}}, "runs on schedule and holds job check-signing-key"},
		{"a trigger in flow style", []workflowEdit{{check, `\non:\n  workflow_dispatch:\n`, "\non: [workflow_dispatch, push]\n"}}, "runs on push and holds job check-signing-key"},
		{"a push trigger through an alias", []workflowEdit{{check, `\non:\n  workflow_dispatch:\n`, "\nrun-name: &push push\non: [workflow_dispatch, *push]\n"}}, "runs on push and holds job check-signing-key"},
		{"a line for a job that's gone", []workflowEdit{{list, listEnd, "release-dispatch.yml\tpublish\trelease-signing\tNPM_TOKEN\tPublishes the release.\n"}}, "lists release-dispatch.yml job publish, which doesn't read a secret"},
		{"a line for a job that reads no secret", []workflowEdit{{list, listEnd, "ci.yml\thygiene\trelease-signing\tNPM_TOKEN\tReads only the workflow token.\n"}}, "lists ci.yml job hygiene, which doesn't read a secret"},
		{"a line for a renamed job", []workflowEdit{{check, `\n  check-signing-key:\n`, "\n  check-key:\n"}}, "lists release-signing-check.yml job check-signing-key, which doesn't read a secret"},
		// The secrets column: a listed job reading a secret its line doesn't
		// name, and a name the job no longer reads.
		{"a listed job reads a secret its line doesn't name", []workflowEdit{{check, `(\n(\s+)GPG_PASSPHRASE: [^\n]*\n)`, "${1}${2}NPM_TOKEN: $${{ secrets.NPM_TOKEN }}\n"}}, "job check-signing-key reads secrets.NPM_TOKEN, which ci/secret-jobs.tsv:5 doesn't name"},
		{"a listed job reads a secret by a quoted key its line doesn't name", []workflowEdit{{check, `(\n(\s+)GPG_PASSPHRASE: [^\n]*\n)`, "${1}${2}NPM_TOKEN: $${{ secrets['npm_token'] }}\n"}}, "job check-signing-key reads secrets.NPM_TOKEN, which ci/secret-jobs.tsv:5 doesn't name"},
		{"a name the job no longer reads", []workflowEdit{{check, `\n\s+GPG_PASSPHRASE: \$\{\{ secrets\.TERRAFORM_PROVIDER_GPG_PASSPHRASE \}\}`, ""}}, "ci/secret-jobs.tsv:5 names TERRAFORM_PROVIDER_GPG_PASSPHRASE for .github/workflows/release-signing-check.yml job check-signing-key, which doesn't read it any more"},
		{"GITHUB_TOKEN in the secrets column", []workflowEdit{{list, `(\trelease-signing\t)(TERRAFORM_PROVIDER_GPG_PRIVATE_KEY)`, "${1}GITHUB_TOKEN,${2}"}}, "ci/secret-jobs.tsv:4's secrets column needs comma-separated secret names"},
		{"a name twice in the secrets column", []workflowEdit{{list, `(\trelease-signing\t)(TERRAFORM_PROVIDER_GPG_PRIVATE_KEY)`, "${1}${2},terraform_provider_gpg_private_key"}}, "ci/secret-jobs.tsv:4's secrets column needs comma-separated secret names"},
		{"an empty name in the secrets column", []workflowEdit{{list, `(\trelease-signing\t)(TERRAFORM_PROVIDER_GPG_PRIVATE_KEY)`, "${1},${2}"}}, "ci/secret-jobs.tsv:4's secrets column needs comma-separated secret names"},
		{"a line with no reason", []workflowEdit{{list, `\tSigns a test file[^\n]*`, "\t "}}, "ci/secret-jobs.tsv:5 needs five tab-separated columns"},
		{"a line with no secrets column", []workflowEdit{{list, `\tTERRAFORM_PROVIDER_GPG_PRIVATE_KEY,[^\t]*(\tSigns a test file)`, "${1}"}}, "ci/secret-jobs.tsv:5 needs five tab-separated columns"},
		{"a line listed twice", []workflowEdit{{list, listEnd, "release-dispatch.yml\tbuild-signed-artifacts\trelease-signing\tTERRAFORM_PROVIDER_GPG_PRIVATE_KEY\tSigns again.\n"}}, "lists release-dispatch.yml job build-signed-artifacts again, after line 4"},
		{"no list", []workflowEdit{{list, "", ""}}, "read ci/secret-jobs.tsv"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			problems := secretScopeProblems(secretScopeFixture(t, c.edits))
			if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, c.want) }) {
				t.Fatalf("no problem says %q; got:\n%s", c.want, strings.Join(problems, "\n"))
			}
		})
	}
}

// The forms GitHub takes that hold to the rules pass too, so the refusals
// above aren't the check refusing anything it can't read.
func TestSecretScopeAccepts(t *testing.T) {
	t.Parallel()
	const check = "workflows/release-signing-check.yml"
	for _, c := range []struct {
		name  string
		edits []workflowEdit
	}{
		{"an environment by name", []workflowEdit{{check, `environment: release-signing`, "environment:\n      name: release-signing"}}},
		{"GITHUB_TOKEN in any case", []workflowEdit{{"workflows/ci.yml", `secrets\.GITHUB_TOKEN`, "secrets.github_token"}}},
		{"a dispatch in flow style", []workflowEdit{{check, `\non:\n  workflow_dispatch:\n`, "\non: [workflow_dispatch]\n"}}},
		{"a job named secrets in needs", []workflowEdit{{"workflows/ci.yml", `JOB_RESULTS: \$\{\{ toJSON\(needs\) \}\}`, "JOB_RESULTS: $${{ needs.secrets.result }}"}}},
		{"a literal and a bracket property named secrets", []workflowEdit{{"workflows/ci.yml", `JOB_RESULTS: \$\{\{ toJSON\(needs\) \}\}`, "JOB_RESULTS: $${{ format('{0} {1}', 'secrets', needs['secrets'].result) }}"}}},
		{"inherit in a job's env", []workflowEdit{{"workflows/ci.yml", `env:\n          GH_TOKEN: \$\{\{ secrets\.GITHUB_TOKEN \}\}`, "env:\n          secrets: inherit\n          GH_TOKEN: $${{ secrets.GITHUB_TOKEN }}"}}},
		{"a dispatch through an alias", []workflowEdit{{check, `\non:\n  workflow_dispatch:\n`, "\nrun-name: &dispatch workflow_dispatch\non: *dispatch\n"}}},
		{"an environment through an alias", []workflowEdit{
			{check, `\non:\n`, "\nrun-name: &signingEnvironment release-signing\non:\n"},
			{check, `environment: release-signing`, "environment: *signingEnvironment"},
		}},
		{"the word secrets in a comment", []workflowEdit{{"workflows/ci.yml", `(\njobs:\n)`, "${1}  # secrets.NPM_TOKEN and toJSON(secrets) in a comment\n"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if problems := secretScopeProblems(secretScopeFixture(t, c.edits)); len(problems) > 0 {
				t.Fatalf("want no problems, got:\n%s", strings.Join(problems, "\n"))
			}
		})
	}
}

func TestSecretScopeRefusesYAMLWorkflow(t *testing.T) {
	t.Parallel()
	root := secretScopeFixture(t, nil)
	writeSecretScopeFile(t, root, "workflows/review.yaml", `on: workflow_dispatch
jobs:
  review:
    runs-on: ubuntu-latest
    steps:
      - env:
          NPM_TOKEN: ${{ secrets.NPM_TOKEN }}
        run: npm publish
`)
	problems := secretScopeProblems(root)
	if !slices.ContainsFunc(problems, func(p string) bool {
		return strings.Contains(p, "review.yaml job review reads secrets.NPM_TOKEN")
	}) {
		t.Fatalf("no problem reports the .yaml workflow's secret:\n%s", strings.Join(problems, "\n"))
	}
}

func TestSecretScopeReadsActionMetadata(t *testing.T) {
	t.Parallel()
	t.Run("only metadata", func(t *testing.T) {
		t.Parallel()
		root := secretScopeFixture(t, nil)
		writeSecretScopeFile(t, root, "actions/example/review-data.yaml", "- terraform\n- opentofu\n")
		if problems := secretScopeProblems(root); len(problems) > 0 {
			t.Fatalf("want no problems, got:\n%s", strings.Join(problems, "\n"))
		}
	})
	for _, name := range []string{"action.yml", "action.yaml"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := secretScopeFixture(t, nil)
			writeSecretScopeFile(t, root, "actions/example/"+name, `name: Read a secret
runs:
  using: composite
  steps:
    - shell: bash
      env:
        NPM_TOKEN: ${{ secrets.NPM_TOKEN }}
      run: printf '%s' "$NPM_TOKEN"
`)
			problems := secretScopeProblems(root)
			if !slices.ContainsFunc(problems, func(p string) bool {
				return strings.Contains(p, "example/"+name+" reads secrets.NPM_TOKEN. An action can't be listed")
			}) {
				t.Fatalf("no problem reports %s's secret:\n%s", name, strings.Join(problems, "\n"))
			}
		})
	}
}

func writeSecretScopeFile(t *testing.T, root, name, text string) {
	t.Helper()
	path := filepath.Join(root, ".github", filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// secretScopeFixture copies .github and ci/secret-jobs.tsv, then applies
// each edit, with paths relative to .github. An edit with no pattern
// removes the file.
func secretScopeFixture(t *testing.T, edits []workflowEdit) string {
	t.Helper()
	root, work := repoRoot(t), t.TempDir()
	if err := os.CopyFS(filepath.Join(work, ".github"), os.DirFS(filepath.Join(root, ".github"))); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, secretJobsFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(work, "ci"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, secretJobsFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, e := range edits {
		path := filepath.Join(work, ".github", e.file)
		if e.pattern == "" {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			continue
		}
		editFirst(t, path, e.pattern, e.replace)
	}
	return work
}

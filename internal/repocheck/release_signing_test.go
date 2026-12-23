package repocheck

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// releaseSigningSecretNames must never appear outside the signing job. Signing
// material only: the client read token is ordinary build input.
var releaseSigningSecretNames = []string{
	"TERRAFORM_PROVIDER_GPG_PRIVATE_KEY",
	"TERRAFORM_PROVIDER_GPG_KEY_FINGERPRINT",
	"TERRAFORM_PROVIDER_GPG_PASSPHRASE",
}

var workflowTagTrigger = regexp.MustCompile(`(?m)^[[:space:]]*tags:[[:space:]]*$`)
var releaseAdvisoryFailureIgnored = regexp.MustCompile(`(?m)\|\|[[:space:]]*(true|:)([[:space:]]*#.*)?[[:space:]]*$`)

type workflowSecretReference struct {
	Name    string
	Dynamic bool
}

func workflowSources(dir string) (map[string]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read workflow directory: %w", err)
	}

	workflows := make(map[string]string, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || (filepath.Ext(entry.Name()) != ".yml" && filepath.Ext(entry.Name()) != ".yaml") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("read workflow %s: %w", entry.Name(), err)
		}
		workflows[entry.Name()] = string(raw)
	}
	return workflows, nil
}

// validateProtectedReleaseSigning keeps release credentials tied to the
// workflow that starts from protected main. The dispatcher validates a tag's
// ancestry and verifies the resulting artifacts before environment-gated signing.
func validateProtectedReleaseSigning(workflows map[string]string) error {
	const (
		dispatcher = "release-dispatch.yml"
		retired    = "release.yml"
		signingJob = "build-signed-artifacts"
	)

	dispatch, ok := workflows[dispatcher]
	if !ok {
		return fmt.Errorf("missing protected release dispatcher %s", dispatcher)
	}
	legacy, ok := workflows[retired]
	if !ok {
		return fmt.Errorf("missing retired tag workflow %s", retired)
	}
	if err := validateReleaseDispatcher(dispatcher, dispatch); err != nil {
		return err
	}
	if err := validateRetiredReleaseWorkflow(retired, legacy); err != nil {
		return err
	}
	if err := validateCBDRecoveryGate(dispatcher, dispatch, workflows["ci.yml"]); err != nil {
		return err
	}

	job, err := validatedReleaseSigningJob(dispatcher, dispatch, signingJob)
	if err != nil {
		return err
	}
	checkJob, err := validateSigningCheck(workflows)
	if err != nil {
		return err
	}
	return validateReleaseSecretScope(workflows, dispatcher, signingJob, job, checkJob)
}

func validateReleaseDispatcher(dispatcher, dispatch string) error {
	if !strings.Contains(dispatch, "workflow_dispatch:") {
		return fmt.Errorf("%s is not manually dispatched", dispatcher)
	}
	// The checks themselves are internal/tools/release/tag.go, tested in
	// that package. Here the dispatcher has to run them, from main's code,
	// on the tag it was given, with the major gate's input as ticked.
	validate, ok := workflowJobBlock(dispatch, "validate-release-tag")
	if !ok {
		return fmt.Errorf("%s has no validate-release-tag job", dispatcher)
	}
	if !strings.Contains(validate, "ref: main") {
		return fmt.Errorf("%s does not require execution from main", dispatcher)
	}
	for _, check := range []struct{ text, what string }{
		{"run: go run ./internal/tools/release tag", "run the tag validation"},
		{"RELEASE_TAG: ${{ inputs.tag }}", "validate the tag it builds"},
		{"ALLOW_MAJOR: ${{ inputs.allow_major && '1' || '0' }}", "give the major version gate its input"},
		{"GH_TOKEN: ${{ github.token }}", "let the validation read the branch's rules and pull requests"},
		{`run: go run ./internal/tools/repoaudit repo-advisories "$RUNNER_TEMP/tagged"`, "check the tagged Go dependencies for repository advisories"},
	} {
		if !strings.Contains(validate, check.text) {
			return fmt.Errorf("%s doesn't %s", dispatcher, check.what)
		}
	}
	if err := validateRepositoryAdvisoryStep(dispatcher, validate); err != nil {
		return err
	}
	if err := validateNoWorkflowDefaults(dispatcher, dispatch); err != nil {
		return err
	}
	if err := validateTagCommitOutput(dispatcher, validate); err != nil {
		return err
	}
	if strings.Contains(dispatch, "push:") || workflowTagTrigger.MatchString(dispatch) {
		return fmt.Errorf("%s must not be tag-triggered", dispatcher)
	}
	return nil
}

// validateNoWorkflowDefaults refuses workflow defaults in the dispatcher. A
// defaults.run.shell would change the shell of every step that names none,
// such as the advisory check.
func validateNoWorkflowDefaults(dispatcher, dispatch string) error {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(dispatch), &doc); err != nil || len(doc.Content) == 0 {
		return fmt.Errorf("%s doesn't parse: %v", dispatcher, err)
	}
	if workflowMappingValue(doc.Content[0], "defaults") != nil {
		return fmt.Errorf("%s must not set defaults, which could give its checks a custom shell", dispatcher)
	}
	return nil
}

// validateTagCommitOutput requires the tag validation job's tag_commit
// output to come from the tag validation step. The CBD recovery gate and the
// signing job check out that commit, and github.sha is main's.
func validateTagCommitOutput(dispatcher, dispatch string) error {
	job, err := validationJob(dispatcher, dispatch)
	if err != nil {
		return err
	}
	steps, err := validationSteps(dispatcher, job)
	if err != nil {
		return err
	}
	bad := fmt.Errorf("%s's validate step must be the tag validation, which outputs the tag's commit", dispatcher)
	if output := mappingValue(mappingValue(job, "outputs"), "tag_commit"); output == nil || output.Value != "${{ steps.validate.outputs.tag_commit }}" {
		return bad
	}
	found := 0
	for _, step := range steps.Content {
		if id := mappingValue(step, "id"); id == nil || id.Value != "validate" {
			continue
		}
		found++
		if run := mappingValue(step, "run"); run == nil || strings.TrimSpace(run.Value) != "go run ./internal/tools/release tag" {
			return bad
		}
	}
	if found != 1 {
		return bad
	}
	return nil
}

func validateRepositoryAdvisoryStep(dispatcher, dispatch string) error {
	err := validateBlockingStep(dispatcher, dispatch, `go run ./internal/tools/repoaudit repo-advisories "$RUNNER_TEMP/tagged"`, "repository advisory check")
	if errors.Is(err, errValidationStepMissing) {
		return fmt.Errorf("%s doesn't check the tagged Go dependencies for repository advisories", dispatcher)
	}
	return err
}

var errValidationStepMissing = errors.New("validation step missing")

// validateBlockingStep finds the validation step that runs command. It has
// to stop the release when it fails: no condition, no continue-on-error, and
// no shell that swallows its exit status. The shell is the runner's bash,
// named or by default, since `shell: true {0}` would run nothing.
func validateBlockingStep(dispatcher, dispatch, command, what string) error {
	command = strings.TrimPrefix(command, "run: ")
	job, err := validationJob(dispatcher, dispatch)
	if err != nil {
		return err
	}
	if nonblocking := mappingValue(job, "continue-on-error"); nonblocking != nil && nonblocking.Value != "false" {
		return fmt.Errorf("%s %s must block the release without continue-on-error or a condition", dispatcher, what)
	}
	if mappingValue(job, "defaults") != nil {
		return fmt.Errorf("%s %s must run in bash, not a custom shell, so its job sets no defaults", dispatcher, what)
	}
	steps, err := validationSteps(dispatcher, job)
	if err != nil {
		return err
	}
	for _, step := range steps.Content {
		run := mappingValue(step, "run")
		if run == nil || !strings.Contains(run.Value, command) {
			continue
		}
		nonblocking := mappingValue(step, "continue-on-error")
		if mappingValue(step, "if") != nil || nonblocking != nil && nonblocking.Value != "false" || releaseAdvisoryFailureIgnored.MatchString(run.Value) {
			return fmt.Errorf("%s %s must block the release without continue-on-error or a condition", dispatcher, what)
		}
		if shell := mappingValue(step, "shell"); shell != nil && shell.Value != "bash" {
			return fmt.Errorf("%s %s must run in bash, not a custom shell", dispatcher, what)
		}
		return nil
	}
	return fmt.Errorf("%s: %w", dispatcher, errValidationStepMissing)
}

func validationJob(dispatcher, dispatch string) (*yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(dispatch), &doc); err != nil || len(doc.Content) == 0 {
		return nil, fmt.Errorf("%s tag validation doesn't parse: %v", dispatcher, err)
	}
	job := doc.Content[0]
	if named := mappingValue(job, "validate-release-tag"); named != nil {
		job = named
	}
	return job, nil
}

func validationSteps(dispatcher string, job *yaml.Node) (*yaml.Node, error) {
	steps := mappingValue(job, "steps")
	if steps == nil || steps.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("%s has no validation steps", dispatcher)
	}
	return steps, nil
}

func validateRetiredReleaseWorkflow(retired, legacy string) error {
	if !strings.Contains(legacy, "workflow_dispatch:") || !strings.Contains(legacy, "exit 1") {
		return fmt.Errorf("%s is not an inert retired workflow", retired)
	}
	if len(workflowSecretReferences(legacy)) > 0 || strings.Contains(legacy, "push:") || workflowTagTrigger.MatchString(legacy) {
		return fmt.Errorf("%s must not receive credentials or run for a tag", retired)
	}

	return nil
}

func validatedReleaseSigningJob(dispatcher, dispatch, signingJob string) (string, error) {
	job, ok := workflowJobBlock(dispatch, signingJob)
	if !ok {
		return "", fmt.Errorf("%s has no %s job", dispatcher, signingJob)
	}
	if err := cbdGateNeeded(dispatcher, dispatch, signingJob, ""); err != nil {
		return "", err
	}
	if !workflowJobUsesReleaseSigningEnvironment(dispatch, signingJob) {
		return "", fmt.Errorf("%s is not gated by the release-signing environment", signingJob)
	}
	needs := workflowJobField(dispatch, signingJob, "needs")
	if !workflowNeedsJob(needs, "validate-release-tag") {
		return "", fmt.Errorf("%s must wait for tag validation", signingJob)
	}
	if !workflowNeedsJob(needs, "verify-release-artifacts") {
		return "", fmt.Errorf("%s must wait for artifact verification", signingJob)
	}

	for _, secret := range releaseSigningSecretNames {
		if !containsStaticSecretReference(workflowSecretReferences(job), secret) {
			return "", fmt.Errorf("%s does not use %s", signingJob, secret)
		}
	}

	return job, nil
}

func validateReleaseSecretScope(workflows map[string]string, dispatcher, signingJob, job, checkJob string) error {
	for name, workflow := range workflows {
		outsideSigningJob := workflow
		switch name {
		case dispatcher:
			outsideSigningJob = strings.Replace(workflow, job, "", 1)
		case signingCheck:
			outsideSigningJob = strings.Replace(workflow, checkJob, "", 1)
		}
		for _, ref := range workflowSecretReferences(outsideSigningJob) {
			if ref.Dynamic {
				return fmt.Errorf("non-static secrets expression appears outside the %s and %s jobs in %s", signingJob, signingCheckJob, name)
			}
			if isReleaseSigningSecret(ref.Name) {
				return fmt.Errorf("%s appears outside the %s and %s jobs in %s", ref.Name, signingJob, signingCheckJob, name)
			}
		}
	}
	return nil
}

const (
	signingCheck    = "release-signing-check.yml"
	signingCheckJob = "check-signing-key"
)

// validateSigningCheck holds release-signing-check.yml, the one other
// workflow that gets the signing key, to the release's own rules: dispatched
// by hand from main and gated by the release-signing environment. It returns
// the job that holds the key. Its action pins, and the key leaving the runner
// however the check ends, are workflowActionProblems' rules, which cover this
// file with every other workflow.
func validateSigningCheck(workflows map[string]string) (string, error) {
	check, ok := workflows[signingCheck]
	if !ok {
		return "", fmt.Errorf("missing signing check %s", signingCheck)
	}
	triggers, err := workflowTriggers(check)
	if err != nil {
		return "", fmt.Errorf("%s: %w", signingCheck, err)
	}
	if !slices.Contains(triggers, "workflow_dispatch") {
		return "", fmt.Errorf("%s is not manually dispatched", signingCheck)
	}
	for _, trigger := range triggers {
		if trigger != "workflow_dispatch" {
			return "", fmt.Errorf("%s runs on %s, and must only be dispatched", signingCheck, trigger)
		}
	}

	guard, ok := workflowJobBlock(check, "require-main")
	if !ok || !strings.Contains(guard, `"$GITHUB_REF" != "refs/heads/main"`) {
		return "", fmt.Errorf("%s does not require execution from main", signingCheck)
	}
	if len(workflowSecretReferences(guard)) > 0 {
		return "", fmt.Errorf("%s gives its require-main job a secret", signingCheck)
	}

	job, ok := workflowJobBlock(check, signingCheckJob)
	if !ok {
		return "", fmt.Errorf("%s has no %s job", signingCheck, signingCheckJob)
	}
	if !strings.Contains(job, "needs: require-main") {
		return "", fmt.Errorf("%s must wait for the main check", signingCheckJob)
	}
	if !workflowJobUsesReleaseSigningEnvironment(check, signingCheckJob) {
		return "", fmt.Errorf("%s is not gated by the release-signing environment", signingCheckJob)
	}
	if !strings.Contains(job, "go run ./internal/tools/release/signingkey secret docs/signing-key.asc") {
		return "", fmt.Errorf("%s doesn't check the key against docs/signing-key.asc", signingCheckJob)
	}
	return job, nil
}

// workflowTriggers returns the events a workflow's on: names, in any of the
// forms GitHub takes: one event, a list, or a mapping, in block or flow
// style. A trigger other than a dispatch would run the signing check, with
// the key, for an event someone else controls, so a line-based match that
// misses `on: {workflow_dispatch: {}, workflow_call: {}}` isn't enough.
func workflowTriggers(workflow string) ([]string, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(workflow), &doc); err != nil {
		return nil, fmt.Errorf("parse workflow: %w", err)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("workflow is not a mapping")
	}
	top := doc.Content[0]
	var on *yaml.Node
	for i := 0; i+1 < len(top.Content); i += 2 {
		if top.Content[i].Value == "on" {
			if on != nil {
				return nil, fmt.Errorf("workflow has on: twice")
			}
			on = resolveYAMLAlias(top.Content[i+1])
		}
	}
	if on == nil {
		return nil, fmt.Errorf("workflow has no on key")
	}
	var triggers []string
	switch on.Kind {
	case yaml.ScalarNode:
		triggers = append(triggers, on.Value)
	case yaml.SequenceNode:
		for _, event := range on.Content {
			triggers = append(triggers, resolveYAMLAlias(event).Value)
		}
	case yaml.MappingNode:
		for i := 0; i < len(on.Content); i += 2 {
			triggers = append(triggers, on.Content[i].Value)
		}
	default:
		return nil, fmt.Errorf("workflow on: is not an event, a list or a mapping")
	}
	return triggers, nil
}

func resolveYAMLAlias(node *yaml.Node) *yaml.Node {
	seen := map[*yaml.Node]bool{}
	for node != nil && node.Kind == yaml.AliasNode && !seen[node] {
		seen[node] = true
		node = node.Alias
	}
	return node
}

func workflowMappingValue(node *yaml.Node, key string) *yaml.Node {
	node = resolveYAMLAlias(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if resolveYAMLAlias(node.Content[i]).Value == key {
			return resolveYAMLAlias(node.Content[i+1])
		}
	}
	return nil
}

func workflowJobField(workflow, name, key string) *yaml.Node {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(workflow), &doc); err != nil || len(doc.Content) == 0 {
		return nil
	}

	jobs := workflowMappingValue(doc.Content[0], "jobs")
	job := workflowMappingValue(jobs, name)
	return workflowMappingValue(job, key)
}

func workflowNeedsJob(needs *yaml.Node, name string) bool {
	if needs == nil {
		return false
	}
	matches := func(node *yaml.Node) bool {
		node = resolveYAMLAlias(node)
		return node != nil && node.Kind == yaml.ScalarNode && node.Tag == "!!str" && node.Value == name
	}
	return matches(needs) || needs.Kind == yaml.SequenceNode && slices.ContainsFunc(needs.Content, matches)
}

func workflowJobUsesReleaseSigningEnvironment(workflow, name string) bool {
	environment := workflowJobField(workflow, name, "environment")
	if environment != nil && environment.Kind == yaml.MappingNode {
		environment = workflowMappingValue(environment, "name")
	}
	return environment != nil && environment.Kind == yaml.ScalarNode && environment.Tag == "!!str" && environment.Value == "release-signing"
}

func workflowSecretReferences(workflow string) []workflowSecretReference {
	var refs []workflowSecretReference
	for _, expression := range githubActionsExpressions(workflow) {
		refs = append(refs, expressionSecretReferences(expression)...)
	}
	return refs
}

func expressionSecretReferences(expression string) (refs []workflowSecretReference) {
	const context = "secrets"
	for i := 0; i < len(expression); {
		if expression[i] == '\'' || expression[i] == '"' {
			i = expressionStringEnd(expression, i)
			continue
		}
		if !hasSecretContext(expression, i) {
			i++
			continue
		}
		end := i + len(context)
		if isSecretProperty(expression, i) {
			i = end
			continue
		}
		ref, next := secretReferenceAfter(expression, end)
		refs = append(refs, ref)
		i = next
	}
	return refs
}

func isSecretProperty(expression string, start int) bool {
	previous := previousExpressionToken(expression, start-1)
	return previous >= 0 && expression[previous] == '.'
}

func secretReferenceAfter(expression string, start int) (workflowSecretReference, int) {
	next := nextExpressionToken(expression, start)
	if next < len(expression) && expression[next] == '.' {
		if name, end, ok := secretPropertyName(expression, next+1); ok {
			return workflowSecretReference{Name: name}, end
		}
	}
	if next < len(expression) && expression[next] == '[' {
		return secretBracketReference(expression, next)
	}
	return workflowSecretReference{Dynamic: true}, start
}

func secretPropertyName(expression string, start int) (string, int, bool) {
	start = nextExpressionToken(expression, start)
	if start >= len(expression) || !isSecretNameStart(expression[start]) {
		return "", start, false
	}
	end := start + 1
	for end < len(expression) && isSecretNameChar(expression[end]) {
		end++
	}
	return expression[start:end], end, true
}

func secretBracketReference(expression string, start int) (workflowSecretReference, int) {
	end := expressionBracketEnd(expression, start)
	if end < 0 {
		return workflowSecretReference{Dynamic: true}, start
	}
	key := strings.TrimSpace(expression[start+1 : end])
	if isStaticSecretKey(key) {
		return workflowSecretReference{Name: key[1 : len(key)-1]}, end + 1
	}
	return workflowSecretReference{Dynamic: true}, end + 1
}

func isStaticSecretKey(key string) bool {
	if len(key) < 2 {
		return false
	}
	quote := key[0]
	if quote != '\'' && quote != '"' {
		return false
	}
	for i := 1; i < len(key); i++ {
		if key[i] != quote {
			continue
		}
		if quote == '\'' && i+1 < len(key) && key[i+1] == '\'' {
			i++
			continue
		}
		return i == len(key)-1
	}
	return false
}

func hasSecretContext(expression string, start int) bool {
	const context = "secrets"
	end := start + len(context)
	if end > len(expression) || !strings.EqualFold(expression[start:end], context) {
		return false
	}
	if start > 0 && isExpressionIdentifierChar(expression[start-1]) {
		return false
	}
	return end == len(expression) || !isExpressionIdentifierChar(expression[end])
}

func isExpressionIdentifierChar(c byte) bool {
	return isSecretNameChar(c)
}

func isSecretNameStart(c byte) bool {
	return c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}

func isSecretNameChar(c byte) bool {
	return isSecretNameStart(c) || c >= '0' && c <= '9' || c == '-'
}

func nextExpressionToken(expression string, start int) int {
	for start < len(expression) && isExpressionSpace(expression[start]) {
		start++
	}
	return start
}

func previousExpressionToken(expression string, start int) int {
	for start >= 0 && isExpressionSpace(expression[start]) {
		start--
	}
	return start
}

func isExpressionSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// expressionStringEnd returns the byte after a quoted string. Two single
// quotes inside a single-quoted string are an escaped quote.
func expressionStringEnd(expression string, start int) int {
	quote := expression[start]
	for i := start + 1; i < len(expression); i++ {
		if expression[i] != quote {
			continue
		}
		if quote == '\'' && i+1 < len(expression) && expression[i+1] == '\'' {
			i++
			continue
		}
		return i + 1
	}
	return len(expression)
}

func expressionBracketEnd(expression string, start int) int {
	depth := 0
	for i := start; i < len(expression); {
		if expression[i] == '\'' || expression[i] == '"' {
			i = expressionStringEnd(expression, i)
			continue
		}
		switch expression[i] {
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return i
			}
		}
		i++
	}
	return -1
}

func githubActionsExpressions(workflow string) []string {
	var expressions []string
	for remainder := workflow; ; {
		start := strings.Index(remainder, "${{")
		if start == -1 {
			return expressions
		}
		remainder = remainder[start+3:]
		end := githubActionsExpressionEnd(remainder)
		if end == -1 {
			return expressions
		}
		expressions = append(expressions, remainder[:end])
		remainder = remainder[end+2:]
	}
}

func githubActionsExpressionEnd(expression string) int {
	for i := 0; i < len(expression); {
		if expression[i] == '\'' {
			i = expressionStringEnd(expression, i)
			continue
		}
		if i+1 < len(expression) && expression[i:i+2] == "}}" {
			return i
		}
		i++
	}
	return -1
}

func containsStaticSecretReference(refs []workflowSecretReference, name string) bool {
	for _, ref := range refs {
		if !ref.Dynamic && strings.EqualFold(ref.Name, name) {
			return true
		}
	}
	return false
}

func isReleaseSigningSecret(name string) bool {
	for _, secret := range releaseSigningSecretNames {
		if strings.EqualFold(name, secret) {
			return true
		}
	}
	return false
}

func workflowJobBlock(workflow, name string) (string, bool) {
	lines := strings.Split(workflow, "\n")
	header := "  " + name + ":"
	start := -1
	for i, line := range lines {
		if line == header {
			start = i
			break
		}
	}
	if start == -1 {
		return "", false
	}

	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		line := lines[i]
		if strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "    ") &&
			strings.HasSuffix(strings.TrimSpace(line), ":") {
			end = i
			break
		}
	}
	return strings.Join(lines[start:end], "\n"), true
}

func TestReleaseInstructionsRequireVerifiedProofSigner(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "RELEASE.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	start := strings.Index(text, "5. **Commit the proof, then dispatch from `main`.**")
	end := strings.Index(text, "6. **Approve.**")
	if start < 0 || end <= start {
		t.Fatal("RELEASE.md has no proof commit and dispatch section")
	}
	section := strings.Join(strings.Fields(text[start:end]), " ")
	for _, want := range []string{
		"git commit -S",
		"GitHub must verify the resulting signature with reason `valid`",
		"the release dispatcher must be both the commit's author and committer",
	} {
		if !strings.Contains(section, want) {
			t.Errorf("proof commit instructions are missing %q", want)
		}
	}
}

func TestProtectedReleaseSigningAcceptsCurrentWorkflows(t *testing.T) {
	if err := validateProtectedReleaseSigning(releaseSigningTestWorkflows(t)); err != nil {
		t.Fatal(err)
	}
}

func TestProtectedReleaseSigningAcceptsEnvironmentForms(t *testing.T) {
	tests := []struct {
		name        string
		environment string
		alias       bool
		keyAlias    bool
	}{
		{
			name:        "flow mapping",
			environment: "environment: {name: release-signing}",
		},
		{
			name:        "block mapping with name and URL",
			environment: "environment:\n      name: release-signing\n      url: https://example.com/release",
		},
		{
			name:        "alias",
			environment: "environment: *release-signing-name",
			alias:       true,
		},
		{
			name:        "alias key",
			environment: "*release-signing-environment: release-signing",
			keyAlias:    true,
		},
	}

	for _, tt := range tests {
		for _, workflow := range []string{"release-dispatch.yml", "release-signing-check.yml"} {
			t.Run(tt.name+"/"+workflow, func(t *testing.T) {
				workflows := releaseSigningTestWorkflows(t)
				if tt.alias {
					workflows[workflow] = strings.Replace(
						workflows[workflow],
						"    runs-on: ubuntu-latest",
						"    environment: &release-signing-name release-signing\n    runs-on: ubuntu-latest",
						1,
					)
				}
				if tt.keyAlias {
					workflows[workflow] = strings.Replace(
						workflows[workflow],
						"    runs-on: ubuntu-latest",
						"    &release-signing-environment environment: release-build\n    runs-on: ubuntu-latest",
						1,
					)
				}
				workflows[workflow] = strings.Replace(
					workflows[workflow],
					"    environment: release-signing",
					"    "+tt.environment,
					1,
				)

				if err := validateProtectedReleaseSigning(workflows); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestProtectedReleaseSigningRejectsSecurityRegressions(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(map[string]string)
		want   string
	}{
		{
			name: "restored tag sourced signing credential",
			mutate: func(workflows map[string]string) {
				workflows["release.yml"] += "\n# historical tag signer\n# ${{ secrets.TERRAFORM_PROVIDER_GPG_PRIVATE_KEY }}\n"
			},
			want: "must not receive credentials",
		},
		{
			name: "signing job without protected environment",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = strings.Replace(
					workflows["release-dispatch.yml"],
					"environment: release-signing",
					"environment: release-build",
					1,
				)
			},
			want: "is not gated by the release-signing environment",
		},
		{
			name: "signing job bypasses artifact verification",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = strings.Replace(
					workflows["release-dispatch.yml"],
					"needs: [validate-release-tag, full-ci, verify-release-artifacts, verify-cbd-recovery]",
					"needs: [validate-release-tag, full-ci, verify-cbd-recovery]",
					1,
				)
			},
			want: "must wait for artifact verification",
		},
		{
			name: "signing job environment alias key resolves to another field",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = strings.Replace(
					workflows["release-dispatch.yml"],
					`    name: "health: Validate release tag"`,
					`    &environment name: "health: Validate release tag"`,
					1,
				)
				workflows["release-dispatch.yml"] = strings.Replace(
					workflows["release-dispatch.yml"],
					"    environment: release-signing",
					"    *environment: release-signing",
					1,
				)
			},
			want: "is not gated by the release-signing environment",
		},
		{
			name: "signing job protected environment only on another job",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = strings.Replace(
					workflows["release-dispatch.yml"], "    environment: release-signing\n", "", 1)
				workflows["release-dispatch.yml"] = strings.Replace(
					workflows["release-dispatch.yml"],
					"    runs-on: ubuntu-latest",
					"    environment: release-signing\n    runs-on: ubuntu-latest",
					1,
				)
			},
			want: "is not gated by the release-signing environment",
		},
		{
			name: "signing job environment alias resolves to another environment",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = strings.Replace(
					workflows["release-dispatch.yml"],
					"    runs-on: ubuntu-latest",
					"    environment: &release-signing-name release-build\n    runs-on: ubuntu-latest",
					1,
				)
				workflows["release-dispatch.yml"] = strings.Replace(
					workflows["release-dispatch.yml"],
					"    environment: release-signing",
					"    environment: *release-signing-name",
					1,
				)
			},
			want: "is not gated by the release-signing environment",
		},
		{
			name: "signing job protected environment only in a comment",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = strings.Replace(
					workflows["release-dispatch.yml"], "    environment: release-signing", "    # environment: release-signing", 1)
			},
			want: "is not gated by the release-signing environment",
		},
		{
			name: "signing job protected environment only in step with",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = strings.Replace(
					workflows["release-dispatch.yml"], "    environment: release-signing\n", "", 1)
				workflows["release-dispatch.yml"] = strings.Replace(
					workflows["release-dispatch.yml"],
					"          ref: ${{ needs.validate-release-tag.outputs.tag_commit }}",
					"          environment: release-signing\n          ref: ${{ needs.validate-release-tag.outputs.tag_commit }}",
					1,
				)
			},
			want: "is not gated by the release-signing environment",
		},
		{
			name: "signing job protected environment only in step run",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = strings.Replace(
					workflows["release-dispatch.yml"], "    environment: release-signing\n", "", 1)
				workflows["release-dispatch.yml"] = strings.Replace(
					workflows["release-dispatch.yml"],
					"      - name: Require release secrets\n",
					"      - run: \"echo 'environment: release-signing'\"\n      - name: Require release secrets\n",
					1,
				)
			},
			want: "is not gated by the release-signing environment",
		},
		{
			name: "signing job environment tagged as something other than a string",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = strings.Replace(
					workflows["release-dispatch.yml"], "environment: release-signing", "environment: !!null release-signing", 1)
			},
			want: "is not gated by the release-signing environment",
		},
		{
			name: "signing job environment expression",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = strings.Replace(
					workflows["release-dispatch.yml"], "environment: release-signing", "environment: ${{ vars.RELEASE_ENVIRONMENT }}", 1)
			},
			want: "is not gated by the release-signing environment",
		},
		{
			name: "tag validation from any branch's code",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = strings.Replace(workflows["release-dispatch.yml"], "ref: main\n", "ref: ${{ inputs.tag }}\n", 1)
			},
			want: "does not require execution from main",
		},
		{
			name: "tag validation that runs nothing",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = strings.Replace(workflows["release-dispatch.yml"], "run: go run ./internal/tools/release tag", "run: 'true'", 1)
			},
			want: "doesn't run the tag validation",
		},
		{
			name: "repository advisories checked on main instead of the tag",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = strings.Replace(workflows["release-dispatch.yml"],
					`repo-advisories "$RUNNER_TEMP/tagged"`, "repo-advisories", 1)
			},
			want: "doesn't check the tagged Go dependencies for repository advisories",
		},
		{
			name: "non-blocking repository advisory check",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = strings.Replace(workflows["release-dispatch.yml"],
					"      - name: Check tagged Go dependencies for published repository advisories\n        env:",
					"      - name: Check tagged Go dependencies for published repository advisories\n        continue-on-error: true\n        env:", 1)
			},
			want: "repository advisory check must block the release",
		},
		{
			name: "repository advisory failure ignored by the shell",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = strings.Replace(workflows["release-dispatch.yml"],
					`repo-advisories "$RUNNER_TEMP/tagged"`, `repo-advisories "$RUNNER_TEMP/tagged" || true`, 1)
			},
			want: "repository advisory check must block the release",
		},
		{
			name: "non-blocking tag validation job",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = strings.Replace(workflows["release-dispatch.yml"],
					"  validate-release-tag:\n", "  validate-release-tag:\n    continue-on-error: true\n", 1)
			},
			want: "repository advisory check must block the release",
		},
		{
			name: "conditional repository advisory check",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = strings.Replace(workflows["release-dispatch.yml"],
					"      - name: Check tagged Go dependencies for published repository advisories\n        env:",
					"      - name: Check tagged Go dependencies for published repository advisories\n        if: false\n        env:", 1)
			},
			want: "repository advisory check must block the release",
		},
		{
			name: "non-blocking repository advisory check in a flow mapping",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = strings.Replace(workflows["release-dispatch.yml"],
					"      - name: Check tagged Go dependencies for published repository advisories\n        env:\n          GH_TOKEN: ${{ github.token }}\n        run: go run ./internal/tools/repoaudit repo-advisories \"$RUNNER_TEMP/tagged\"",
					"      - {name: Check tagged Go dependencies for published repository advisories, continue-on-error: true, env: {GH_TOKEN: '${{ github.token }}'}, run: go run ./internal/tools/repoaudit repo-advisories \"$RUNNER_TEMP/tagged\"}", 1)
			},
			want: "repository advisory check must block the release",
		},
		// Review L4: a custom shell runs nothing and exits 0.
		{
			name: "repository advisory check in a custom shell",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = replaceOnce(t, workflows["release-dispatch.yml"],
					"      - name: Check tagged Go dependencies for published repository advisories\n        env:",
					"      - name: Check tagged Go dependencies for published repository advisories\n        shell: true {0}\n        env:")
			},
			want: "repository advisory check must run in bash, not a custom shell",
		},
		{
			name: "repository advisory check in a shell that sets its own variables",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = replaceOnce(t, workflows["release-dispatch.yml"],
					"      - name: Check tagged Go dependencies for published repository advisories\n        env:",
					"      - name: Check tagged Go dependencies for published repository advisories\n        shell: sh -c \"TAG_COMMIT=$GITHUB_SHA exec bash -e $0\" {0}\n        env:")
			},
			want: "repository advisory check must run in bash, not a custom shell",
		},
		{
			name: "repository advisory check in the tag validation job's default shell",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = replaceOnce(t, workflows["release-dispatch.yml"],
					"  validate-release-tag:\n", "  validate-release-tag:\n    defaults:\n      run:\n        shell: true {0}\n")
			},
			want: "repository advisory check must run in bash, not a custom shell",
		},
		{
			name: "dispatcher default shell",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = replaceOnce(t, workflows["release-dispatch.yml"],
					"\njobs:\n", "\ndefaults:\n  run:\n    shell: true {0}\n\njobs:\n")
			},
			want: "must not set defaults, which could give its checks a custom shell",
		},
		{
			name: "tag commit output from another step",
			mutate: func(workflows map[string]string) {
				dispatch := replaceOnce(t, workflows["release-dispatch.yml"], "      - id: validate\n", "      - id: validated\n")
				const tagCommand = "        run: go run ./internal/tools/release tag\n"
				workflows["release-dispatch.yml"] = replaceOnce(t, dispatch, tagCommand,
					tagCommand+"      - id: validate\n        run: echo \"tag_commit=$GITHUB_SHA\" >> \"$GITHUB_OUTPUT\"\n")
			},
			want: "validate step must be the tag validation",
		},
		{
			name: "tag commit output from main",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = replaceOnce(t, workflows["release-dispatch.yml"],
					"      tag_commit: ${{ steps.validate.outputs.tag_commit }}\n", "      tag_commit: ${{ github.sha }}\n")
			},
			want: "validate step must be the tag validation",
		},
		{
			name: "tag validation of another tag",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = strings.Replace(workflows["release-dispatch.yml"], "RELEASE_TAG: ${{ inputs.tag }}", "RELEASE_TAG: v0.1.0", 1)
			},
			want: "doesn't validate the tag it builds",
		},
		{
			name: "major gate always cleared",
			mutate: func(workflows map[string]string) {
				workflows["release-dispatch.yml"] = strings.Replace(workflows["release-dispatch.yml"], "ALLOW_MAJOR: ${{ inputs.allow_major && '1' || '0' }}", "ALLOW_MAJOR: '1'", 1)
			},
			want: "doesn't give the major version gate its input",
		},
		{
			name: "signing check without protected environment",
			mutate: func(workflows map[string]string) {
				workflows["release-signing-check.yml"] = strings.Replace(
					workflows["release-signing-check.yml"], "environment: release-signing", "environment: release-build", 1)
			},
			want: "check-signing-key is not gated by the release-signing environment",
		},
		{
			name: "signing check protected environment only in a comment",
			mutate: func(workflows map[string]string) {
				workflows["release-signing-check.yml"] = strings.Replace(
					workflows["release-signing-check.yml"], "    environment: release-signing", "    # environment: release-signing", 1)
			},
			want: "check-signing-key is not gated by the release-signing environment",
		},
		{
			name: "signing check protected environment only in step with",
			mutate: func(workflows map[string]string) {
				workflows["release-signing-check.yml"] = strings.Replace(
					workflows["release-signing-check.yml"], "    environment: release-signing\n", "", 1)
				workflows["release-signing-check.yml"] = strings.Replace(
					workflows["release-signing-check.yml"],
					"          persist-credentials: false",
					"          environment: release-signing\n          persist-credentials: false",
					1,
				)
			},
			want: "check-signing-key is not gated by the release-signing environment",
		},
		{
			name: "signing check protected environment only in step run",
			mutate: func(workflows map[string]string) {
				workflows["release-signing-check.yml"] = strings.Replace(
					workflows["release-signing-check.yml"], "    environment: release-signing\n", "", 1)
				workflows["release-signing-check.yml"] = strings.Replace(
					workflows["release-signing-check.yml"],
					"      - name: Sign and verify with the release key\n",
					"      - run: \"echo environment: release-signing\"\n      - name: Sign and verify with the release key\n",
					1,
				)
			},
			want: "check-signing-key is not gated by the release-signing environment",
		},
		{
			name: "signing check environment expression",
			mutate: func(workflows map[string]string) {
				workflows["release-signing-check.yml"] = strings.Replace(
					workflows["release-signing-check.yml"], "environment: release-signing", "environment: ${{ vars.RELEASE_ENVIRONMENT }}", 1)
			},
			want: "check-signing-key is not gated by the release-signing environment",
		},
		{
			name: "signing check runs from any branch",
			mutate: func(workflows map[string]string) {
				workflows["release-signing-check.yml"] = strings.Replace(
					workflows["release-signing-check.yml"], `"$GITHUB_REF" != "refs/heads/main"`, `-z "$GITHUB_REF"`, 1)
			},
			want: "release-signing-check.yml does not require execution from main",
		},
		{
			name: "signing check doesn't wait for the main check",
			mutate: func(workflows map[string]string) {
				workflows["release-signing-check.yml"] = strings.Replace(
					workflows["release-signing-check.yml"], "    needs: require-main\n", "", 1)
			},
			want: "must wait for the main check",
		},
		{
			name: "signing check on a schedule",
			mutate: func(workflows map[string]string) {
				workflows["release-signing-check.yml"] = strings.Replace(
					workflows["release-signing-check.yml"], "  workflow_dispatch:\n", "  workflow_dispatch:\n  schedule:\n    - cron: \"0 0 * * *\"\n", 1)
			},
			want: "must only be dispatched",
		},
		{
			name: "signing check on workflow_call in a flow mapping",
			mutate: func(workflows map[string]string) {
				workflows["release-signing-check.yml"] = strings.Replace(
					workflows["release-signing-check.yml"], "on:\n  workflow_dispatch:\n", "on: {workflow_dispatch: {}, workflow_call: {}}\n", 1)
			},
			want: "runs on workflow_call, and must only be dispatched",
		},
		{
			name: "signing check on push in a list",
			mutate: func(workflows map[string]string) {
				workflows["release-signing-check.yml"] = strings.Replace(
					workflows["release-signing-check.yml"], "on:\n  workflow_dispatch:\n", "on: [workflow_dispatch, push]\n", 1)
			},
			want: "runs on push, and must only be dispatched",
		},
		{
			name: "signing check on one event that isn't a dispatch",
			mutate: func(workflows map[string]string) {
				workflows["release-signing-check.yml"] = strings.Replace(
					workflows["release-signing-check.yml"], "on:\n  workflow_dispatch:\n", "on: push\n", 1)
			},
			want: "is not manually dispatched",
		},
		{
			name: "signing check on pull requests",
			mutate: func(workflows map[string]string) {
				workflows["release-signing-check.yml"] = strings.Replace(
					workflows["release-signing-check.yml"], "  workflow_dispatch:\n", "  workflow_dispatch:\n  pull_request:\n", 1)
			},
			want: "must only be dispatched",
		},
		{
			name: "signing check against no committed key",
			mutate: func(workflows map[string]string) {
				workflows["release-signing-check.yml"] = strings.Replace(
					workflows["release-signing-check.yml"], "signingkey secret docs/signing-key.asc", "signingkey secret /dev/null", 1)
			},
			want: "doesn't check the key against docs/signing-key.asc",
		},
		{
			name: "signing check gives the main check a secret",
			mutate: func(workflows map[string]string) {
				workflows["release-signing-check.yml"] = strings.Replace(
					workflows["release-signing-check.yml"], "      - name: Refuse a run from another branch\n", "      - name: Refuse a run from another branch\n        env:\n          K: ${{ secrets.TERRAFORM_PROVIDER_GPG_PRIVATE_KEY }}\n", 1)
			},
			want: "gives its require-main job a secret",
		},
		{
			name: "signing key in another job of the signing check",
			mutate: func(workflows map[string]string) {
				workflows["release-signing-check.yml"] += "\n  report:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo ${{ secrets.TERRAFORM_PROVIDER_GPG_PASSPHRASE }}\n"
			},
			want: "TERRAFORM_PROVIDER_GPG_PASSPHRASE appears outside the build-signed-artifacts and check-signing-key jobs in release-signing-check.yml",
		},
		{
			name: "signing check missing",
			mutate: func(workflows map[string]string) {
				delete(workflows, "release-signing-check.yml")
			},
			want: "missing signing check",
		},
		{
			name: "retired workflow triggered by tags",
			mutate: func(workflows map[string]string) {
				workflows["release.yml"] = strings.Replace(
					workflows["release.yml"],
					"workflow_dispatch:",
					"push:\n    tags:\n      - 'v*'",
					1,
				)
			},
			want: "is not an inert retired workflow",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workflows := releaseSigningTestWorkflows(t)
			tt.mutate(workflows)

			err := validateProtectedReleaseSigning(workflows)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("validateProtectedReleaseSigning() error = %v, want %q", err, tt.want)
			}
		})
	}
}

// replaceOnce edits the one copy of old in s. The regression table's
// closures hold the parent test, so a missing anchor is an Errorf there,
// and the unedited workflow then fails the subtest too.
func replaceOnce(t *testing.T, s, old, replacement string) string {
	t.Helper()
	if n := strings.Count(s, old); n != 1 {
		t.Errorf("found %d copies of %q to edit, want 1", n, old)
	}
	return strings.Replace(s, old, replacement, 1)
}

func TestWorkflowSecretReferences(t *testing.T) {
	tests := []struct {
		name       string
		expression string
		want       []workflowSecretReference
	}{
		{
			name:       "closing delimiter in a string",
			expression: "${{ format('}}{0}', secrets.X) }}",
			want:       []workflowSecretReference{{Name: "X"}},
		},
		{
			name:       "escaped quote before a closing delimiter in a string",
			expression: "${{ format('it''s }}', secrets.X) }}",
			want:       []workflowSecretReference{{Name: "X"}},
		},
		{
			name:       "literal and bracket property",
			expression: "${{ 'secrets' }} ${{ needs['secrets'].result }}",
		},
		{
			name:       "dot property",
			expression: "${{ needs.secrets.result }}",
		},
		{
			name:       "nested index in a bracket key",
			expression: `${{ secrets['REVIEW_A'&&fromJSON('["REVIEW_B"]')[0]||'REVIEW_C'] }}`,
			want:       []workflowSecretReference{{Dynamic: true}},
		},
		{
			name:       "format() concatenation in a bracket key",
			expression: "${{ secrets['' || format('{0}{1}', 'REVIEW_', 'B') || 'REVIEW_C'] }}",
			want:       []workflowSecretReference{{Dynamic: true}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := workflowSecretReferences(tt.expression); !slices.Equal(got, tt.want) {
				t.Fatalf("workflowSecretReferences() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestProtectedReleaseSigningRejectsSecretExpressionsOutsideSigningJob(t *testing.T) {
	tests := []struct {
		name       string
		expression string
		want       string
	}{
		{
			name:       "direct property",
			expression: "${{ secrets.TERRAFORM_PROVIDER_GPG_PRIVATE_KEY }}",
			want:       "TERRAFORM_PROVIDER_GPG_PRIVATE_KEY appears outside the build-signed-artifacts and check-signing-key jobs",
		},
		{
			name:       "single quoted index",
			expression: "${{ secrets['TERRAFORM_PROVIDER_GPG_PRIVATE_KEY'] }}",
			want:       "TERRAFORM_PROVIDER_GPG_PRIVATE_KEY appears outside the build-signed-artifacts and check-signing-key jobs",
		},
		{
			name:       "double quoted index",
			expression: `${{ secrets["TERRAFORM_PROVIDER_GPG_PRIVATE_KEY"] }}`,
			want:       "TERRAFORM_PROVIDER_GPG_PRIVATE_KEY appears outside the build-signed-artifacts and check-signing-key jobs",
		},
		{
			name:       "dynamic index",
			expression: "${{ secrets[env.NAME] }}",
			want:       "non-static secrets expression appears outside the build-signed-artifacts and check-signing-key jobs",
		},
		{
			name:       "whole secret context",
			expression: "${{ toJSON(secrets) }}",
			want:       "non-static secrets expression appears outside the build-signed-artifacts and check-signing-key jobs",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workflows := releaseSigningTestWorkflows(t)
			addReleaseExpressionOutsideSigningJob(workflows, tt.expression)

			err := validateProtectedReleaseSigning(workflows)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("validateProtectedReleaseSigning() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestProtectedReleaseSigningAllowsSecretExpressionsInsideSigningJob(t *testing.T) {
	expressions := []string{
		"${{ secrets.TERRAFORM_PROVIDER_GPG_PRIVATE_KEY }}",
		"${{ secrets['TERRAFORM_PROVIDER_GPG_PRIVATE_KEY'] }}",
		`${{ secrets["TERRAFORM_PROVIDER_GPG_PRIVATE_KEY"] }}`,
		"${{ secrets[env.NAME] }}",
		"${{ toJSON(secrets) }}",
	}

	for _, expression := range expressions {
		t.Run(expression, func(t *testing.T) {
			workflows := releaseSigningTestWorkflows(t)
			addReleaseExpressionInsideSigningJob(workflows, expression)

			if err := validateProtectedReleaseSigning(workflows); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func addReleaseExpressionOutsideSigningJob(workflows map[string]string, expression string) {
	workflows["release-dispatch.yml"] += "\n  report:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo " + expression + "\n"
}

func addReleaseExpressionInsideSigningJob(workflows map[string]string, expression string) {
	const marker = "      - name: Validate signed release artifacts"
	workflows["release-dispatch.yml"] = strings.Replace(
		workflows["release-dispatch.yml"],
		marker,
		"      - run: echo "+expression+"\n"+marker,
		1,
	)
}

func releaseSigningTestWorkflows(t *testing.T) map[string]string {
	t.Helper()

	workflows, err := workflowSources(filepath.Join(repoRoot(t), ".github", "workflows"))
	if err != nil {
		t.Fatal(err)
	}
	return workflows
}

// validateRotationReminder keeps the nightly's rotation reminder wired: the
// signing-key job hands what's due to signing-key-reminder even when it
// fails, and the reminder runs on main, after it, with the job's result.
func validateRotationReminder(workflows map[string]string) error {
	const nightly = "nightly.yml"
	dates, ok := workflowJobBlock(workflows[nightly], "signing-key")
	if !ok {
		return fmt.Errorf("%s has no signing-key job", nightly)
	}
	for _, text := range []string{
		`SIGNING_KEY_DUE_FILE="$RUNNER_TEMP/due" make signing-key-check || status=$?`,
		`due: ${{ steps.dates.outputs.due }}`,
		`exit "$status"`,
	} {
		if !strings.Contains(dates, text) {
			return fmt.Errorf("signing-key doesn't hand what's due to the reminder: missing %s", text)
		}
	}
	reminder, ok := workflowJobBlock(workflows[nightly], "signing-key-reminder")
	if !ok {
		return fmt.Errorf("%s has no signing-key-reminder job", nightly)
	}
	for _, check := range []struct{ text, what string }{
		{"needs: signing-key", "wait for the signing key check"},
		{"if: ${{ always() && github.ref == 'refs/heads/main' }}", "run after a failed check, on main only"},
		{"DUE: ${{ needs.signing-key.outputs.due }}", "read what's due"},
		{"RESULT: ${{ needs.signing-key.result }}", "read the check's result"},
		{"go run ./internal/tools/release signing-reminder", "run the signing reminder"},
	} {
		if !strings.Contains(reminder, check.text) {
			return fmt.Errorf("signing-key-reminder doesn't %s", check.what)
		}
	}
	return nil
}

func TestRotationReminderAcceptsCurrentNightly(t *testing.T) {
	if err := validateRotationReminder(releaseSigningTestWorkflows(t)); err != nil {
		t.Fatal(err)
	}
}

func TestRotationReminderRejectsRegressions(t *testing.T) {
	tests := []struct{ name, old, new, want string }{
		{"due not written", `SIGNING_KEY_DUE_FILE="$RUNNER_TEMP/due" make signing-key-check`, "make signing-key-check", "missing SIGNING_KEY_DUE_FILE"},
		{"due not an output", "due: ${{ steps.dates.outputs.due }}", "due: ''", "missing due:"},
		{"near expiry passes", `exit "$status"`, "exit 0", `missing exit "$status"`},
		{"reminder skipped after a failed check", "if: ${{ always() && github.ref == 'refs/heads/main' }}\n    runs-on: ubuntu-latest\n    permissions:\n      issues: write", "if: ${{ github.ref == 'refs/heads/main' }}\n    runs-on: ubuntu-latest\n    permissions:\n      issues: write", "run after a failed check"},
		{"reminder doesn't read the due keys", "DUE: ${{ needs.signing-key.outputs.due }}", "DUE: ''", "read what's due"},
		{"reminder doesn't read the result", "RESULT: ${{ needs.signing-key.result }}", "RESULT: success", "read the check's result"},
		{"reminder runs nothing", "go run ./internal/tools/release signing-reminder", "true", "run the signing reminder"},
		{"reminder gone", "  signing-key-reminder:\n", "  other:\n", "no signing-key-reminder job"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workflows := releaseSigningTestWorkflows(t)
			mutated := strings.Replace(workflows["nightly.yml"], tt.old, tt.new, 1)
			if mutated == workflows["nightly.yml"] {
				t.Fatal("the mutation matched nothing, so it tests nothing")
			}
			workflows["nightly.yml"] = mutated
			err := validateRotationReminder(workflows)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("validateRotationReminder() error = %v, want %q", err, tt.want)
			}
		})
	}
}

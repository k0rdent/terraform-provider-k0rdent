package repocheck

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The release's CBD recovery gate: three jobs in the dispatcher, from main.
// Two run the CBD recovery test on the validated tag commit, one CLI each,
// and upload only the log. The third never runs tag code: it builds the
// checker from main and checks both logs. A stopped create_before_destroy
// replacement with a fixed create_token has to keep its object. The tag's
// own ci.yml and Makefile have no say in it.
//
// Tag code can change the runner it runs on, through GITHUB_PATH, GITHUB_ENV
// or the runner's files, so it never shares one with the checker or with the
// other CLI. It still writes the log it's judged by. No layout closes that,
// since the test runs before the upload, and code review guards it.
const (
	cbdGateJob       = "verify-cbd-recovery"
	cbdGateTagCommit = "${{ needs.validate-release-tag.outputs.tag_commit }}"
	cbdGateTagPath   = "tagged"
	cbdGateRunner    = "ubuntu-latest"
	cbdGateBuild     = `go build -o "$RUNNER_TEMP/cbdgate" ./internal/tools/release/cbdgate`
	// cbdGateRun is the whole parent test. Go renames a subtest whose name an
	// earlier one took to name#01, which a -run naming the cases would drop.
	// The checker refuses any renamed case, and needs the four by name.
	cbdGateRun = `^TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject$`
)

// cbdGateCLIs are the two CLIs the gate runs, the environment variable that
// pins each, the ci.yml job whose one-entry matrix holds the same pin, and
// the dispatcher job that runs its cases.
var cbdGateCLIs = []struct{ cli, versionEnv, ciJob, caseJob string }{
	{"terraform", "TERRAFORM_VERSION", "cbd-recovery", "cbd-cases-terraform"},
	{"tofu", "TOFU_VERSION", "cbd-recovery-opentofu", "cbd-cases-tofu"},
}

var cbdGateJobs = []string{"cbd-cases-terraform", "cbd-cases-tofu", cbdGateJob}

func cbdGateLog(cli string) string { return `"$RUNNER_TEMP/cbd-recovery-` + cli + `.log"` }

// cbdGateScript is the exact run of one CLI's cases. pipefail carries go
// test's exit status through tee, so a failing case fails its job.
func cbdGateScript(cli, version string) []string {
	return []string{
		"set -euo pipefail",
		`cli="$GITHUB_WORKSPACE/.tools/cli/` + cli + "-" + version + "/" + cli + `"`,
		`TF_ACC=1 TF_ACC_TERRAFORM_PATH="$cli" go test -tags=testmatrix ./internal/acceptance/ -run '` + cbdGateRun + `' -v -count=1 2>&1 | tee ` + cbdGateLog(cli),
	}
}

// cbdGateCheckScript is the exact run of the decision for one CLI: fetch
// the log's artifact by id, then the checker refuses it unless its sha256
// is the upload's and the four cases passed.
func cbdGateCheckScript(cli string) []string {
	zip := `"$RUNNER_TEMP/cbd-recovery-` + cli + `.zip"`
	return []string{
		"set -euo pipefail",
		`gh api "repos/$GITHUB_REPOSITORY/actions/artifacts/$ARTIFACT_ID/zip" > ` + zip,
		`"$RUNNER_TEMP/cbdgate" ` + zip + ` "$ARTIFACT_DIGEST"`,
	}
}

// The steps the gate's jobs run, in order. In a case job everything before
// the tag's checkout is main's code. The decision runs only main's code.
const (
	stepCheckoutMain = "check out main"
	stepSetupGo      = "set up Go"
	stepBuildChecker = "build the checker"
	stepInstall      = "install "
	stepCheckoutTag  = "check out the tag"
	stepRun          = "run the cases under "
	stepUpload       = "upload the log"
	stepCheck        = "check the log of "
)

func cbdGateSteps(job string) []string {
	for _, c := range cbdGateCLIs {
		if job == c.caseJob {
			return []string{stepCheckoutMain, stepSetupGo, stepInstall + c.cli, stepCheckoutTag, stepRun + c.cli, stepUpload}
		}
	}
	return []string{stepCheckoutMain, stepSetupGo, stepBuildChecker, stepCheck + "terraform", stepCheck + "tofu"}
}

// The gate's rules, one per property. cbdGateRules switches one off, so its
// test can show that the edit it refuses gets through without it.
const (
	ruleJob         = "jobs"
	ruleSigning     = "signing waits"
	ruleDecision    = "decision waits"
	ruleBlocking    = "blocking"
	ruleEnv         = "no env"
	rulePermissions = "read only"
	ruleCredentials = "no credentials"
	ruleRunner      = "hosted runner"
	ruleSteps       = "known steps"
	ruleOrder       = "main first"
	ruleCheckout    = "tag checkout"
	ruleMain        = "main checkout"
	ruleCache       = "no cache"
	ruleChecker     = "checker from main"
	rulePins        = "pins"
	ruleShell       = "bash"
	ruleWorkdir     = "in the tag"
	ruleCases       = "the cases"
	ruleUpload      = "only the log"
	ruleDownload    = "that job's log"
	ruleCount       = "four by name"
	ruleScript      = "nothing else"
)

var cbdGateAllRules = []string{ruleJob, ruleSigning, ruleDecision, ruleBlocking, ruleEnv, rulePermissions, ruleCredentials, ruleRunner,
	ruleSteps, ruleOrder, ruleCheckout, ruleMain, ruleCache, ruleChecker, rulePins, ruleShell, ruleWorkdir, ruleCases, ruleUpload,
	ruleDownload, ruleCount, ruleScript}

var (
	checkoutAction    = regexp.MustCompile(`^actions/checkout@[0-9a-f]{40}$`)
	setupGoAction     = regexp.MustCompile(`^actions/setup-go@[0-9a-f]{40}$`)
	uploadAction      = regexp.MustCompile(`^actions/upload-artifact@[0-9a-f]{40}$`)
	cbdGateCredential = regexp.MustCompile(`(?i)github\s*\.\s*token|github\s*\[\s*'token'\s*\]|secrets\s*[.\[]`)
)

// validateCBDRecoveryGate holds the gate's jobs to their shape, every rule on.
func validateCBDRecoveryGate(dispatcher, dispatch, ci string) error {
	return cbdGateRules(dispatcher, dispatch, ci, "")
}

// cbdGate reports the first broken rule, skipping the one named off.
type cbdGate struct {
	dispatcher, off string
	err             error
}

func (g *cbdGate) rule(name, job string, broken bool, format string, args ...any) {
	if g.err == nil && broken && name != g.off {
		where := strings.TrimSpace(g.dispatcher + " " + job)
		g.err = fmt.Errorf("%s "+format, append([]any{where}, args...)...)
	}
}

func cbdGateRules(dispatcher, dispatch, ci, off string) error {
	g := &cbdGate{dispatcher: dispatcher, off: off}
	root, err := workflowRoot(dispatcher, dispatch)
	if err != nil {
		return err
	}
	jobs := map[string]*yaml.Node{}
	for _, name := range cbdGateJobs {
		job := resolveYAMLAlias(workflowMappingValue(workflowMappingValue(root, "jobs"), name))
		g.rule(ruleJob, name, job == nil || job.Kind != yaml.MappingNode,
			"is missing. The CBD recovery gate runs each CLI's cases on the tagged commit, and a job that runs no tag code checks them")
		jobs[name] = job
	}
	if g.err != nil {
		return g.err
	}
	pins, err := cbdGateCIPins(ci)
	if err != nil {
		return err
	}
	g.rule(ruleEnv, "", workflowMappingValue(root, "env") != nil || workflowMappingValue(root, "defaults") != nil,
		"must set no env or defaults, which reach the CBD recovery gate's jobs")
	steps := map[string]map[string]*yaml.Node{}
	for _, name := range cbdGateJobs {
		steps[name] = g.stepRules(name, jobs[name])
	}
	for _, name := range cbdGateJobs {
		g.jobRules(name, jobs[name], steps[name])
	}
	if g.err != nil || slices.ContainsFunc(cbdGateJobs, func(name string) bool { return steps[name] == nil }) {
		return g.err
	}
	for _, c := range cbdGateCLIs {
		s := steps[c.caseJob]
		g.checkoutRules(c.caseJob, jobs[c.caseJob], s[stepCheckoutTag])
		// The Terraform cases run the version their one-entry matrix
		// installed, and pinRules holds that matrix to ci.yml's pin.
		version := pins[c.cli]
		if c.cli == "terraform" {
			version = "${{ matrix.terraform }}"
		}
		g.runRules(c.caseJob, s[stepRun+c.cli], c.cli, version)
		g.uploadRules(c.caseJob, jobs[c.caseJob], s[stepUpload], c.cli)
		g.checkRules(steps[cbdGateJob][stepCheck+c.cli], c.cli, c.caseJob)
	}
	g.pinRules(jobs, steps, pins)
	g.checkerRules(steps[cbdGateJob][stepBuildChecker])
	needs := cbdGateNeeds(jobs[cbdGateJob])
	slices.Sort(needs)
	g.rule(ruleDecision, cbdGateJob, !slices.Equal(needs, []string{"cbd-cases-terraform", "cbd-cases-tofu"}),
		"must wait for cbd-cases-terraform and cbd-cases-tofu, and only those")
	return g.err
}

func workflowRoot(name, text string) (*yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil || len(doc.Content) == 0 {
		return nil, fmt.Errorf("%s doesn't parse: %v", name, err)
	}
	return doc.Content[0], nil
}

// jobRules: each job fails the release when it fails, runs with no env or
// defaults, on a GitHub-hosted runner with no container or services, with
// read access only and no credentials. The decision alone reads artifacts,
// with the token only its check steps get.
func (g *cbdGate) jobRules(name string, job *yaml.Node, steps map[string]*yaml.Node) {
	nonblocking := func(node *yaml.Node) bool {
		c := workflowMappingValue(node, "continue-on-error")
		return workflowMappingValue(node, "if") != nil || c != nil && c.Value != "false"
	}
	checkEnv := map[*yaml.Node]bool{}
	for _, c := range cbdGateCLIs {
		if env := workflowMappingValue(steps[stepCheck+c.cli], "env"); env != nil {
			checkEnv[env] = true
		}
	}
	stepEnv := func(step *yaml.Node) bool {
		step = resolveYAMLAlias(step)
		for _, c := range cbdGateCLIs {
			if step == steps[stepInstall+c.cli] {
				return false
			}
		}
		env := workflowMappingValue(step, "env")
		return env != nil && !checkEnv[env]
	}
	var stepList []*yaml.Node
	if list := workflowMappingValue(job, "steps"); list != nil {
		stepList = list.Content
	}
	g.rule(ruleBlocking, name, nonblocking(job) || slices.ContainsFunc(stepList, nonblocking),
		"must block the release: no if and no continue-on-error")
	g.rule(ruleEnv, name, workflowMappingValue(job, "env") != nil || workflowMappingValue(job, "defaults") != nil ||
		slices.ContainsFunc(stepList, stepEnv),
		"must set no env or defaults, on the job or a step")
	perms, want := workflowMappingValue(job, "permissions"), []string{"contents", "read"}
	if name == cbdGateJob {
		want = append(want, "actions", "read")
	}
	var got []string
	if perms != nil && perms.Kind == yaml.MappingNode {
		for _, n := range perms.Content {
			got = append(got, resolveYAMLAlias(n).Value)
		}
	}
	g.rule(rulePermissions, name, !slices.Equal(got, want), "must have exactly these permissions: %s", strings.Join(want, " "))
	values := strings.Join(scalarValues(job, checkEnv), "\n")
	g.rule(ruleCredentials, name, workflowMappingValue(job, "environment") != nil ||
		len(workflowSecretReferences(values)) > 0 || cbdGateCredential.MatchString(values),
		"must get no secrets, environment or token")
	runsOn := workflowMappingValue(job, "runs-on")
	g.rule(ruleRunner, name, runsOn == nil || runsOn.Kind != yaml.ScalarNode || runsOn.Value != cbdGateRunner ||
		workflowMappingValue(job, "container") != nil || workflowMappingValue(job, "services") != nil,
		"must run on a fresh %s runner, with no container and no services", cbdGateRunner)
}

// stepRules names each step by what it does, and requires each of the job's
// known steps once, in order. A step it doesn't know, such as one that
// writes GITHUB_ENV, a checker built beside tag code or the tag checked out
// where the checker runs, is refused.
func (g *cbdGate) stepRules(name string, job *yaml.Node) map[string]*yaml.Node {
	steps := workflowMappingValue(job, "steps")
	g.rule(ruleSteps, name, steps == nil || steps.Kind != yaml.SequenceNode, "has no steps")
	if steps == nil || steps.Kind != yaml.SequenceNode {
		return nil
	}
	known := cbdGateSteps(name)
	byKind := map[string]*yaml.Node{}
	var order []string
	for _, step := range steps.Content {
		step = resolveYAMLAlias(step)
		kind := cbdGateStepKind(step)
		if !slices.Contains(known, kind) {
			g.rule(ruleSteps, name, true, "has a step the gate doesn't know there, at line %d", step.Line)
			continue
		}
		g.rule(ruleSteps, name, byKind[kind] != nil, "has two steps that %s", kind)
		byKind[kind] = step
		order = append(order, kind)
	}
	for _, kind := range known {
		if byKind[kind] == nil {
			g.rule(ruleSteps, name, true, "has no step that would %s", kind)
			return nil
		}
	}
	g.rule(ruleOrder, name, !slices.Equal(order, known),
		"must run main's steps before anything from the tag, in the order: %s", strings.Join(known, ", "))
	return byKind
}

// cbdGateStepKind recognizes a step by what it does. The rules then check
// what it says, so a recognized step with a wrong value gets that rule's
// message.
func cbdGateStepKind(step *yaml.Node) string {
	uses, run, with := workflowMappingValue(step, "uses"), workflowMappingValue(step, "run"), workflowMappingValue(step, "with")
	switch {
	case uses != nil && checkoutAction.MatchString(uses.Value) && workflowMappingValue(with, "path") == nil:
		return stepCheckoutMain
	case uses != nil && checkoutAction.MatchString(uses.Value):
		return stepCheckoutTag
	case uses != nil && setupGoAction.MatchString(uses.Value):
		return stepSetupGo
	case uses != nil && strings.HasPrefix(uses.Value, "actions/upload-artifact@"):
		return stepUpload
	case run != nil && strings.TrimSpace(run.Value) == installCLI:
		for _, c := range cbdGateCLIs {
			if workflowMappingValue(workflowMappingValue(step, "env"), c.versionEnv) != nil {
				return stepInstall + c.cli
			}
		}
	case run != nil && strings.Contains(run.Value, "go build"):
		return stepBuildChecker
	case run != nil:
		for _, c := range cbdGateCLIs {
			switch {
			case strings.Contains(run.Value, `cli="$GITHUB_WORKSPACE/.tools/cli/`+c.cli+"-"):
				return stepRun + c.cli
			case strings.Contains(run.Value, "cbd-recovery-"+c.cli+".zip"):
				return stepCheck + c.cli
			}
		}
	}
	return ""
}

// checkoutRules: a case job checks out main's code, then the tag's commit,
// by the SHA the tag validation resolved, into its own directory. Without
// the needs, that expression is empty and checkout would fetch the
// workflow's commit. Every job's other checkout is main and only main.
func (g *cbdGate) checkoutRules(name string, job, tag *yaml.Node) {
	needed := slices.Contains(cbdGateNeeds(job), "validate-release-tag")
	with := workflowMappingValue(tag, "with")
	ref, path := workflowMappingValue(with, "ref"), workflowMappingValue(with, "path")
	g.rule(ruleCheckout, name, !needed || ref == nil || ref.Value != cbdGateTagCommit || path == nil || path.Value != cbdGateTagPath,
		"must check out the validated tag commit, %s, into %s, after validate-release-tag", cbdGateTagCommit, cbdGateTagPath)
}

// checkerRules: the checker built from main, in bash, in the decision.
func (g *cbdGate) checkerRules(build *yaml.Node) {
	run, shell := workflowMappingValue(build, "run"), workflowMappingValue(build, "shell")
	g.rule(ruleChecker, cbdGateJob, strings.TrimSpace(run.Value) != cbdGateBuild || workflowMappingValue(build, "working-directory") != nil ||
		shell == nil || shell.Value != "bash",
		"must build the checker from main, in bash, not a custom shell: %s", cbdGateBuild)
}

// pinRules: every job's main checkout and Go, Terraform from the one-entry
// matrix, OpenTofu as a literal, each the pin of ci.yml's job for that CLI.
func (g *cbdGate) pinRules(jobs map[string]*yaml.Node, steps map[string]map[string]*yaml.Node, pins map[string]string) {
	for _, name := range cbdGateJobs {
		mainWith := workflowMappingValue(steps[name][stepCheckoutMain], "with")
		mainRef := workflowMappingValue(mainWith, "ref")
		g.rule(ruleMain, name, mainRef == nil || mainRef.Value != "main" || !onlyKeys(mainWith, "ref", "persist-credentials"),
			"must check out main, and only main")
		with := workflowMappingValue(steps[name][stepSetupGo], "with")
		cache, file := workflowMappingValue(with, "cache"), workflowMappingValue(with, "go-version-file")
		g.rule(ruleCache, name, cache == nil || cache.Value != "false" || file == nil || file.Value != ".go-release-version",
			"must build with .go-release-version and cache: false, since a cache another job wrote could shape what it builds")
	}
	terraform, tofu := jobs["cbd-cases-terraform"], jobs["cbd-cases-tofu"]
	strategy := workflowMappingValue(terraform, "strategy")
	matrix := workflowMappingValue(strategy, "matrix")
	list := workflowMappingValue(matrix, "terraform")
	terraformInstall := steps["cbd-cases-terraform"][stepInstall+"terraform"]
	tofuInstall := steps["cbd-cases-tofu"][stepInstall+"tofu"]
	terraformEnv := workflowMappingValue(terraformInstall, "env")
	tofuEnv := workflowMappingValue(tofuInstall, "env")
	terraformVersion, tofuVersion := workflowMappingValue(terraformEnv, "TERRAFORM_VERSION"), workflowMappingValue(tofuEnv, "TOFU_VERSION")
	g.rule(rulePins, "cbd-cases-terraform", !onlyKeys(strategy, "matrix") || !onlyKeys(matrix, "terraform") || list == nil ||
		list.Kind != yaml.SequenceNode || len(list.Content) != 1 || list.Content[0].Value != pins["terraform"] ||
		terraformVersion.Value != "${{ matrix.terraform }}" || !onlyKeys(terraformEnv, "TERRAFORM_VERSION") ||
		!onlyKeys(terraformInstall, "name", "env", "run"),
		"must pin Terraform %s, the pin of ci.yml's cbd-recovery job, in a one-entry matrix", pins["terraform"])
	g.rule(rulePins, "cbd-cases-tofu", workflowMappingValue(tofu, "strategy") != nil || tofuVersion.Value != pins["tofu"] ||
		!onlyKeys(tofuEnv, "TOFU_VERSION") || !onlyKeys(tofuInstall, "name", "env", "run"),
		"must pin OpenTofu %s, the pin of ci.yml's cbd-recovery-opentofu job", pins["tofu"])
}

// runRules: one CLI's cases, in bash, in the tag's checkout, with the exact
// script.
func (g *cbdGate) runRules(name string, step *yaml.Node, cli, version string) {
	want := cbdGateScript(cli, version)
	got := scriptLines(step)
	g.bashRule(name, step, got, cli)
	dir := workflowMappingValue(step, "working-directory")
	g.rule(ruleWorkdir, name, dir == nil || dir.Value != cbdGateTagPath, "must run its %s cases in the tag's checkout, %s", cli, cbdGateTagPath)
	g.rule(ruleCases, name, !slices.Contains(got, want[1]) || !slices.Contains(got, want[2]),
		"must run the whole CBD recovery test under %s, with -v -count=1, into %s", cli, cbdGateLog(cli))
	g.scriptRule(name, got, want, cli)
}

// uploadRules: the case job uploads its log and nothing else, with an
// action pinned by SHA, and its outputs are that upload's id and digest.
func (g *cbdGate) uploadRules(name string, job, step *yaml.Node, cli string) {
	uses, id, with := workflowMappingValue(step, "uses"), workflowMappingValue(step, "id"), workflowMappingValue(step, "with")
	value := func(node *yaml.Node, key, want string) bool {
		v := workflowMappingValue(node, key)
		return v != nil && v.Value == want
	}
	outputs := workflowMappingValue(job, "outputs")
	g.rule(ruleUpload, name, !uploadAction.MatchString(uses.Value) || id == nil || id.Value != "upload" ||
		!onlyKeys(with, "name", "path", "if-no-files-found") ||
		!value(with, "name", "cbd-recovery-"+cli+"-log") || !value(with, "path", "${{ runner.temp }}/cbd-recovery-"+cli+".log") ||
		!value(with, "if-no-files-found", "error") ||
		!onlyKeys(outputs, "artifact-id", "artifact-digest") ||
		!value(outputs, "artifact-id", "${{ steps.upload.outputs.artifact-id }}") ||
		!value(outputs, "artifact-digest", "${{ steps.upload.outputs.artifact-digest }}"),
		"must upload only %s, with actions/upload-artifact pinned by SHA, and output that upload's artifact-id and artifact-digest", cbdGateLog(cli))
}

// checkRules: the decision fetches the log by the artifact id that CLI's
// case job output, and the checker needs that job's digest and then the
// four cases by name.
func (g *cbdGate) checkRules(step *yaml.Node, cli, caseJob string) {
	want := cbdGateCheckScript(cli)
	got := scriptLines(step)
	g.bashRule(cbdGateJob, step, got, cli)
	env := workflowMappingValue(step, "env")
	value := func(key, want string) bool {
		v := workflowMappingValue(env, key)
		return v != nil && v.Value == want
	}
	g.rule(ruleDownload, cbdGateJob, !onlyKeys(env, "GH_TOKEN", "ARTIFACT_ID", "ARTIFACT_DIGEST") || !value("GH_TOKEN", "${{ github.token }}") ||
		!value("ARTIFACT_ID", "${{ needs."+caseJob+".outputs.artifact-id }}") ||
		!value("ARTIFACT_DIGEST", "${{ needs."+caseJob+".outputs.artifact-digest }}") ||
		!slices.Contains(got, want[1]),
		"must fetch the %s log by the artifact id %s output, with only the job's token", cli, caseJob)
	g.rule(ruleCount, cbdGateJob, !slices.Contains(got, want[2]),
		"must check the %s log's digest, and that the four CBD recovery cases passed by name: %s", cli, want[2])
	g.scriptRule(cbdGateJob, got, want, cli)
}

func scriptLines(step *yaml.Node) []string {
	return strings.Split(strings.TrimSpace(workflowMappingValue(step, "run").Value), "\n")
}

func (g *cbdGate) bashRule(name string, step *yaml.Node, got []string, cli string) {
	shell := workflowMappingValue(step, "shell")
	g.rule(ruleShell, name, shell == nil || shell.Value != "bash" || !slices.Contains(got, "set -euo pipefail"),
		"must run its %s step in bash, not a custom shell, with set -euo pipefail", cli)
}

// scriptRule: every line is one of the script's, in order, so nothing can
// stop the script early or change what it runs.
func (g *cbdGate) scriptRule(name string, got, want []string, cli string) {
	var kept []string
	for _, line := range want {
		if slices.Contains(got, line) {
			kept = append(kept, line)
		}
	}
	g.rule(ruleScript, name, !slices.Equal(got, kept), "must run exactly this for %s:\n%s", cli, strings.Join(want, "\n"))
}

func cbdGateNeeds(job *yaml.Node) []string {
	var needs []string
	switch n := resolveYAMLAlias(workflowMappingValue(job, "needs")); {
	case n == nil:
	case n.Kind == yaml.ScalarNode:
		needs = []string{n.Value}
	case n.Kind == yaml.SequenceNode:
		for _, e := range n.Content {
			needs = append(needs, resolveYAMLAlias(e).Value)
		}
	}
	return needs
}

// cbdGateCIPins reads the first full CI recovery pin for each CLI.
// The dispatcher uses the hardware Terraform pin and the newest OpenTofu.
func cbdGateCIPins(ci string) (map[string]string, error) {
	root, err := workflowRoot("ci.yml", ci)
	if err != nil {
		return nil, err
	}
	pins := map[string]string{}
	for _, c := range cbdGateCLIs {
		job := workflowMappingValue(workflowMappingValue(root, "jobs"), c.ciJob)
		list := workflowMappingValue(workflowMappingValue(workflowMappingValue(job, "strategy"), "matrix"), c.cli)
		if list == nil || list.Kind != yaml.SequenceNode || len(list.Content) == 0 {
			return nil, fmt.Errorf("ci.yml's %s job must pin a %s version in its matrix", c.ciJob, c.cli)
		}
		pins[c.cli] = list.Content[0].Value
	}
	return pins, nil
}

// cbdGateNeeded: the signing job waits for tag validation and the gate's
// decision, and has no if, since if: always() or failure() would run it
// after the gate failed.
func cbdGateNeeded(dispatcher, dispatch, signingJob, off string) error {
	root, err := workflowRoot(dispatcher, dispatch)
	if err != nil {
		return err
	}
	job := workflowMappingValue(workflowMappingValue(root, "jobs"), signingJob)
	needs := cbdGateNeeds(job)
	if !slices.Contains(needs, "validate-release-tag") {
		return fmt.Errorf("%s must wait for tag validation", signingJob)
	}
	if off != ruleSigning && (!slices.Contains(needs, cbdGateJob) || workflowMappingValue(job, "if") != nil) {
		return fmt.Errorf("%s must wait for %s to pass, with no if that could run it anyway", signingJob, cbdGateJob)
	}
	return nil
}

// onlyKeys reports whether node is a mapping with no key outside keys, and
// no key twice. A merge key is a key outside them.
func onlyKeys(node *yaml.Node, keys ...string) bool {
	node = resolveYAMLAlias(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return false
	}
	var seen []string
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := resolveYAMLAlias(node.Content[i]).Value
		if !slices.Contains(keys, key) || slices.Contains(seen, key) {
			return false
		}
		seen = append(seen, key)
	}
	return true
}

// scalarValues is every key and value under node, aliases followed once,
// without its comments, skipping the nodes in skip.
func scalarValues(node *yaml.Node, skip map[*yaml.Node]bool) []string {
	var values []string
	seen := map[*yaml.Node]bool{}
	var walk func(*yaml.Node)
	walk = func(n *yaml.Node) {
		if n == nil || seen[n] || skip[n] {
			return
		}
		seen[n] = true
		if n.Kind == yaml.ScalarNode {
			values = append(values, n.Value)
		}
		walk(n.Alias)
		for _, child := range n.Content {
			walk(child)
		}
	}
	walk(node)
	return values
}

// The gate's pins are ci.yml's, and ci.yml's are the release's own: the
// hardware Terraform pin, and the newer line of the OpenTofu acceptance
// matrix.
func TestCBDRecoveryGatePinsAreTheReleasePins(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "internal", "tools", "release", "proof.go"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^const hardwareTerraform = "terraform/([0-9.]+)"$`).FindSubmatch(raw)
	if m == nil {
		t.Fatal("internal/tools/release/proof.go has no hardwareTerraform pin")
	}
	jobs := readCIWorkflow(t).Jobs
	terraform := jobs["testacc"].Strategy.Matrix.Terraform
	if len(terraform) == 0 {
		t.Fatal("ci.yml's testacc has no matrix")
	}
	newestTerraform := slices.MaxFunc(terraform, compareVersions)
	if got := jobs["cbd-recovery"].Strategy.Matrix.Terraform; !slices.Equal(got, []string{string(m[1]), newestTerraform}) {
		t.Errorf("ci.yml's cbd-recovery runs Terraform %v, want hardware pin %s and newest pin %s", got, m[1], newestTerraform)
	}
	tofu := jobs["testacc-opentofu"].Strategy.Matrix.Tofu
	if len(tofu) == 0 {
		t.Fatal("ci.yml's testacc-opentofu has no matrix")
	}
	newest := slices.MaxFunc(tofu, compareVersions)
	if got := jobs["cbd-recovery-opentofu"].Strategy.Matrix.Tofu; !slices.Equal(got, []string{newest}) {
		t.Errorf("ci.yml's cbd-recovery-opentofu runs OpenTofu %v, want the newer acceptance pin %s", got, newest)
	}
}

// cbdGateCase removes one property of the gate. want is the message that
// names it, and rule is the one rule that refuses it.
type cbdGateCase struct {
	name, rule, want string
	edit             func(t *testing.T, dispatch string) string
}

// inJob edits the one copy of old inside job.
func inJob(job, old, replacement string) func(*testing.T, string) string {
	return func(t *testing.T, dispatch string) string {
		t.Helper()
		block, ok := workflowJobBlock(dispatch, job)
		if !ok {
			t.Fatalf("no %s job to edit", job)
		}
		return strings.Replace(dispatch, block, replaceOnce(t, block, old, replacement), 1)
	}
}

func inDispatch(old, replacement string) func(*testing.T, string) string {
	return func(t *testing.T, dispatch string) string {
		t.Helper()
		return replaceOnce(t, dispatch, old, replacement)
	}
}

func edits(steps ...func(*testing.T, string) string) func(*testing.T, string) string {
	return func(t *testing.T, dispatch string) string {
		t.Helper()
		for _, step := range steps {
			dispatch = step(t, dispatch)
		}
		return dispatch
	}
}

const (
	tfJob            = "cbd-cases-terraform"
	tofuJob          = "cbd-cases-tofu"
	gateTerraformRun = "      - name: Run the CBD recovery cases under Terraform\n"
	gateTofuRun      = "      - name: Run the CBD recovery cases under OpenTofu\n"
	gateBuild        = "      - name: Build the CBD recovery checker from main\n"
	gateCheckTF      = "      - name: Check the CBD recovery cases under Terraform\n"
	gateCheckTofu    = "      - name: Check the CBD recovery cases under OpenTofu\n"
	gateUpload       = "      - id: upload\n"
	gateRunsOn       = "    runs-on: ubuntu-latest\n"
	gateTimeout      = "    timeout-minutes: 30\n"
	gateVerifyTime   = "    timeout-minutes: 10\n"
	gateTofuInstall  = "      - name: Install the pinned OpenTofu\n        env:\n          TOFU_VERSION: \"1.13.11\"\n        run: make install-cli\n"
	gateTFInstall    = "      - name: Install the pinned Terraform\n        env:\n          TERRAFORM_VERSION: ${{ matrix.terraform }}\n        run: make install-cli\n"
	gateTagCheckout  = "      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1  # v7.0.1\n        with:\n          ref: " +
		cbdGateTagCommit + "\n          path: tagged\n          fetch-depth: 1\n          persist-credentials: false\n"
	gateTFGoTest = "          TF_ACC=1 TF_ACC_TERRAFORM_PATH=\"$cli\" go test -tags=testmatrix ./internal/acceptance/ -run '" + cbdGateRun +
		"' -v -count=1 2>&1 | tee \"$RUNNER_TEMP/cbd-recovery-terraform.log\"\n"
	gateTFChecker = "          \"$RUNNER_TEMP/cbdgate\" \"$RUNNER_TEMP/cbd-recovery-terraform.zip\" \"$ARTIFACT_DIGEST\"\n"
	gateBuildStep = gateBuild + "        shell: bash\n        run: go build -o \"$RUNNER_TEMP/cbdgate\" ./internal/tools/release/cbdgate\n"
)

var cbdGateCases = []cbdGateCase{
	{"decision job missing", ruleJob, "verify-cbd-recovery is missing", inDispatch("\n  verify-cbd-recovery:\n", "\n  verify-cbd-elsewhere:\n")},
	{"a case job missing", ruleJob, "cbd-cases-tofu is missing", inDispatch("\n  cbd-cases-tofu:\n", "\n  cbd-cases-elsewhere:\n")},

	{"signing doesn't wait for the gate", ruleSigning, "must wait for verify-cbd-recovery to pass",
		inDispatch("needs: [validate-release-tag, full-ci, verify-release-artifacts, verify-cbd-recovery]", "needs: [validate-release-tag, full-ci, verify-release-artifacts]")},
	{"signing runs whatever the gate did", ruleSigning, "must wait for verify-cbd-recovery to pass",
		inDispatch("needs: [validate-release-tag, full-ci, verify-release-artifacts, verify-cbd-recovery]\n", "needs: [validate-release-tag, full-ci, verify-release-artifacts, verify-cbd-recovery]\n    if: always()\n")},

	{"the decision doesn't wait for OpenTofu", ruleDecision, "must wait for cbd-cases-terraform and cbd-cases-tofu",
		inJob(cbdGateJob, "needs: [cbd-cases-terraform, cbd-cases-tofu]", "needs: [cbd-cases-terraform]")},
	{"the decision waits for nothing", ruleDecision, "must wait for cbd-cases-terraform and cbd-cases-tofu",
		inJob(cbdGateJob, "    needs: [cbd-cases-terraform, cbd-cases-tofu]\n", "")},

	{"conditional case job", ruleBlocking, "cbd-cases-terraform must block the release", inJob(tfJob, gateTimeout, gateTimeout+"    if: false\n")},
	{"non-blocking Terraform cases", ruleBlocking, "cbd-cases-terraform must block the release", inJob(tfJob, gateTerraformRun, gateTerraformRun+"        continue-on-error: true\n")},
	{"non-blocking upload", ruleBlocking, "cbd-cases-tofu must block the release", inJob(tofuJob, gateUpload, gateUpload+"        continue-on-error: true\n")},
	{"conditional OpenTofu cases", ruleBlocking, "cbd-cases-tofu must block the release", inJob(tofuJob, gateTofuRun, gateTofuRun+"        if: success()\n")},
	{"non-blocking decision", ruleBlocking, "verify-cbd-recovery must block the release", inJob(cbdGateJob, gateVerifyTime, gateVerifyTime+"    continue-on-error: true\n")},
	{"conditional OpenTofu check", ruleBlocking, "verify-cbd-recovery must block the release", inJob(cbdGateJob, gateCheckTofu, gateCheckTofu+"        if: inputs.allow_major\n")},

	{"env on the cases", ruleEnv, "cbd-cases-terraform must set no env", inJob(tfJob, gateTerraformRun, gateTerraformRun+"        env:\n          GOFLAGS: -run=^$\n")},
	{"env on a case job", ruleEnv, "cbd-cases-tofu must set no env", inJob(tofuJob, gateTimeout, gateTimeout+"    env:\n      TF_ACC: \"\"\n")},
	{"env on the workflow", ruleEnv, "must set no env or defaults, which reach", inDispatch("\njobs:\n", "\nenv:\n  GOFLAGS: -count=1\n\njobs:\n")},
	{"defaults on a case job", ruleEnv, "cbd-cases-terraform must set no env", inJob(tfJob, gateTimeout, gateTimeout+"    defaults:\n      run:\n        working-directory: tagged\n")},
	{"env on the checker build", ruleEnv, "verify-cbd-recovery must set no env", inJob(cbdGateJob, gateBuild, gateBuild+"        env:\n          GOFLAGS: -tags=stub\n")},

	{"more than read on a case job", rulePermissions, "cbd-cases-terraform must have exactly these permissions: contents read",
		inJob(tfJob, "      contents: read\n", "      contents: read\n      actions: read\n")},
	{"write on a case job", rulePermissions, "cbd-cases-tofu must have exactly these permissions", inJob(tofuJob, "      contents: read\n", "      contents: write\n")},
	{"no permissions on a case job", rulePermissions, "cbd-cases-tofu must have exactly these permissions", inJob(tofuJob, "    permissions:\n      contents: read\n", "")},
	{"write on the decision", rulePermissions, "verify-cbd-recovery must have exactly these permissions: contents read actions read",
		inJob(cbdGateJob, "      actions: read\n", "      actions: write\n")},

	{"the signing environment on a case job", ruleCredentials, "cbd-cases-terraform must get no secrets, environment or token", inJob(tfJob, gateTimeout, gateTimeout+"    environment: release-signing\n")},
	{"a case job's token", ruleCredentials, "cbd-cases-tofu must get no secrets, environment or token",
		inJob(tofuJob, `name: "health: Run CBD recovery cases under OpenTofu"`, `name: "health: Run CBD recovery cases under OpenTofu ${{ github.token }}"`)},
	{"a secret in the decision", ruleCredentials, "verify-cbd-recovery must get no secrets, environment or token",
		inJob(cbdGateJob, `name: "health: Verify CBD recovery under Terraform and OpenTofu"`, `name: "health: Verify CBD recovery under Terraform and OpenTofu ${{ secrets.TOKEN }}"`)},

	{"a step that sets GITHUB_ENV", ruleSteps, "cbd-cases-terraform has a step the gate doesn't know there",
		inJob(tfJob, gateTerraformRun, "      - run: echo GOFLAGS=-run=^$ >> \"$GITHUB_ENV\"\n"+gateTerraformRun)},
	// The review's probes, as edits that would bring them back.
	{"P2: the checker built where tag code runs", ruleSteps, "cbd-cases-terraform has a step the gate doesn't know there",
		inJob(tfJob, gateTFInstall, gateTFInstall+gateBuildStep)},
	{"P2: the decision checks out the tag", ruleSteps, "verify-cbd-recovery has a step the gate doesn't know there",
		inJob(cbdGateJob, gateBuild, gateTagCheckout+gateBuild)},
	{"P5: the OpenTofu cases after the Terraform cases", ruleSteps, "cbd-cases-terraform has a step the gate doesn't know there",
		inJob(tfJob, gateUpload, "      - name: Run the CBD recovery cases under OpenTofu too\n        shell: bash\n        working-directory: tagged\n        run: |\n          set -euo pipefail\n          cli=\"$GITHUB_WORKSPACE/.tools/cli/tofu-1.13.11/tofu\"\n"+gateUpload)},

	{"an install after the tag's checkout", ruleOrder, "cbd-cases-tofu must run main's steps before anything from the tag",
		edits(inJob(tofuJob, gateTofuInstall, ""), inJob(tofuJob, gateTofuRun, gateTofuInstall+gateTofuRun))},
	{"the checker built after the checks", ruleOrder, "verify-cbd-recovery must run main's steps before anything from the tag",
		edits(inJob(cbdGateJob, gateBuildStep, ""), inJob(cbdGateJob, gateCheckTofu, gateBuildStep+gateCheckTofu))},

	{"main's commit instead of the tag's", ruleCheckout, "cbd-cases-terraform must check out the validated tag commit",
		inJob(tfJob, "          ref: "+cbdGateTagCommit+"\n", "          ref: ${{ github.sha }}\n")},
	{"the tag's checkout over main's", ruleCheckout, "cbd-cases-tofu must check out the validated tag commit",
		inJob(tofuJob, "          path: tagged\n", "          path: .\n")},
	{"no needs, so an empty tag commit", ruleCheckout, "cbd-cases-terraform must check out the validated tag commit",
		inJob(tfJob, "    needs: validate-release-tag\n", "")},

	{"main checkout of the tag", ruleMain, "cbd-cases-terraform must check out main", inJob(tfJob, "          ref: main\n", "          ref: "+cbdGateTagCommit+"\n")},
	{"the decision's checkout of another repository", ruleMain, "verify-cbd-recovery must check out main",
		inJob(cbdGateJob, "          ref: main\n", "          ref: main\n          repository: someone/fork\n")},

	{"a restored cache", ruleCache, "cbd-cases-tofu must build with .go-release-version and cache: false", inJob(tofuJob, "          cache: false\n", "          cache: true\n")},
	{"another Go for the checker", ruleCache, "verify-cbd-recovery must build with .go-release-version and cache: false",
		inJob(cbdGateJob, "          go-version-file: .go-release-version\n", "          go-version: stable\n")},

	{"the checker from elsewhere", ruleChecker, "must build the checker from main", inJob(cbdGateJob, "./internal/tools/release/cbdgate", "./cmd/cbdgate")},
	{"the checker built in another directory", ruleChecker, "must build the checker from main", inJob(cbdGateJob, gateBuild, gateBuild+"        working-directory: internal\n")},
	{"a shell that writes a stub checker", ruleChecker, "must build the checker from main, in bash, not a custom shell",
		inJob(cbdGateJob, gateBuild+"        shell: bash\n", gateBuild+`        shell: bash -c 'printf "#!/bin/sh\nexit 0\n" > "$RUNNER_TEMP/cbdgate"; chmod +x "$RUNNER_TEMP/cbdgate"' {0}`+"\n")},

	{"another Terraform", rulePins, "must pin Terraform 1.15.5", inJob(tfJob, `terraform: ["1.15.5"]`, `terraform: ["1.17.2"]`)},
	{"another OpenTofu", rulePins, "must pin OpenTofu 1.13.11", inJob(tofuJob, `TOFU_VERSION: "1.13.11"`, `TOFU_VERSION: "1.12.13"`)},
	{"an OpenTofu install in another directory", rulePins, "must pin OpenTofu 1.13.11",
		inJob(tofuJob, gateTofuInstall, gateTofuInstall+"        working-directory: tagged\n")},
	{"an extra installer environment variable", rulePins, "must pin OpenTofu 1.13.11",
		inJob(tofuJob, `TOFU_VERSION: "1.13.11"`, "TOFU_VERSION: \"1.13.11\"\n          MAKEFLAGS: -n")},
	{"Terraform outside the matrix", rulePins, "must pin Terraform 1.15.5", inJob(tfJob, "TERRAFORM_VERSION: ${{ matrix.terraform }}", `TERRAFORM_VERSION: "1.17.2"`)},
	{"a second matrix leg", rulePins, "must pin Terraform 1.15.5", inJob(tfJob, `terraform: ["1.15.5"]`, `terraform: ["1.15.5", "1.17.2"]`)},
	{"an OpenTofu matrix", rulePins, "must pin OpenTofu 1.13.11", inJob(tofuJob, gateTimeout, gateTimeout+"    strategy:\n      matrix:\n        tofu: [\"1.13.11\", \"1.12.13\"]\n")},

	{"a custom shell for the cases", ruleShell, "cbd-cases-terraform must run its terraform step in bash, not a custom shell",
		inJob(tfJob, gateTerraformRun+"        shell: bash\n", gateTerraformRun+"        shell: true {0}\n")},
	{"cases that keep going", ruleShell, "cbd-cases-tofu must run its tofu step in bash",
		inJob(tofuJob, "        run: |\n          set -euo pipefail\n", "        run: |\n")},
	{"a custom shell for a check", ruleShell, "verify-cbd-recovery must run its tofu step in bash, not a custom shell",
		inJob(cbdGateJob, gateCheckTofu+"        shell: bash\n", gateCheckTofu+"        shell: true {0}\n")},

	{"the cases on main", ruleWorkdir, "cbd-cases-terraform must run its terraform cases in the tag's checkout",
		inJob(tfJob, gateTerraformRun+"        shell: bash\n        working-directory: tagged\n", gateTerraformRun+"        shell: bash\n")},

	{"no cases", ruleCases, "cbd-cases-terraform must run the whole CBD recovery test under terraform", inJob(tfJob, gateTFGoTest, "")},

	{"the log and the checkout", ruleUpload, "cbd-cases-terraform must upload only", inJob(tfJob, "path: ${{ runner.temp }}/cbd-recovery-terraform.log", "path: ${{ runner.temp }}")},
	{"no log uploaded is fine", ruleUpload, "cbd-cases-tofu must upload only", inJob(tofuJob, "if-no-files-found: error", "if-no-files-found: warn")},
	{"a digest from another step", ruleUpload, "cbd-cases-tofu must upload only",
		inJob(tofuJob, "artifact-digest: ${{ steps.upload.outputs.artifact-digest }}", "artifact-digest: ${{ steps.digest.outputs.sha256 }}")},
	{"an upload action by tag", ruleUpload, "cbd-cases-terraform must upload only",
		inJob(tfJob, "uses: actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9", "uses: actions/upload-artifact@v7")},

	{"the other CLI's log", ruleDownload, "verify-cbd-recovery must fetch the terraform log by the artifact id cbd-cases-terraform output",
		inJob(cbdGateJob, "ARTIFACT_ID: ${{ needs.cbd-cases-terraform.outputs.artifact-id }}", "ARTIFACT_ID: ${{ needs.cbd-cases-tofu.outputs.artifact-id }}")},
	{"the other CLI's digest", ruleDownload, "verify-cbd-recovery must fetch the tofu log",
		inJob(cbdGateJob, "ARTIFACT_DIGEST: ${{ needs.cbd-cases-tofu.outputs.artifact-digest }}", "ARTIFACT_DIGEST: ${{ needs.cbd-cases-terraform.outputs.artifact-digest }}")},
	{"a stronger token", ruleDownload, "verify-cbd-recovery must fetch the terraform log",
		inJob(cbdGateJob, gateCheckTF+"        shell: bash\n        env:\n          GH_TOKEN: ${{ github.token }}\n", gateCheckTF+"        shell: bash\n        env:\n          GH_TOKEN: ${{ secrets.RELEASE_TOKEN }}\n")},

	{"no check", ruleCount, "verify-cbd-recovery must check the terraform log's digest", inJob(cbdGateJob, gateTFChecker, "")},

	{"a case script that stops first", ruleScript, "cbd-cases-terraform must run exactly this for terraform",
		inJob(tfJob, "          set -euo pipefail\n          cli=\"$GITHUB_WORKSPACE/.tools/cli/terraform-${{ matrix.terraform }}/terraform\"\n", "          set -euo pipefail\n          exit 0\n          cli=\"$GITHUB_WORKSPACE/.tools/cli/terraform-${{ matrix.terraform }}/terraform\"\n")},
	{"a check that stops first", ruleScript, "verify-cbd-recovery must run exactly this for tofu",
		inJob(cbdGateJob, "          set -euo pipefail\n          gh api \"repos/$GITHUB_REPOSITORY/actions/artifacts/$ARTIFACT_ID/zip\" > \"$RUNNER_TEMP/cbd-recovery-tofu.zip\"\n",
			"          set -euo pipefail\n          exit 0\n          gh api \"repos/$GITHUB_REPOSITORY/actions/artifacts/$ARTIFACT_ID/zip\" > \"$RUNNER_TEMP/cbd-recovery-tofu.zip\"\n")},
}

// runnerCases: each job runs on a fresh hosted runner, with no container a
// tag could have chosen and no service beside it.
func runnerCases() []cbdGateCase {
	var cases []cbdGateCase
	for _, job := range cbdGateJobs {
		want := job + " must run on a fresh ubuntu-latest runner, with no container and no services"
		cases = append(cases,
			cbdGateCase{job + " on a self-hosted runner", ruleRunner, want, inJob(job, gateRunsOn, "    runs-on: self-hosted\n")},
			cbdGateCase{job + " in a container", ruleRunner, want, inJob(job, gateRunsOn, gateRunsOn+"    container: ubuntu:24.04\n")},
			cbdGateCase{job + " beside a service", ruleRunner, want, inJob(job, gateRunsOn, gateRunsOn+"    services:\n      fake:\n        image: nginx:1.27\n")},
		)
	}
	return cases
}

// Edits that more than one rule refuses. Each still has to be refused.
var cbdGateOverlapCases = []cbdGateCase{
	{"P4: both CLIs installed beside tag code", ruleSteps, "cbd-cases-terraform has a step the gate doesn't know there",
		inJob(tfJob, gateTFInstall, gateTFInstall+gateTofuInstall)},
	{"the cases name a version instead of the matrix's", ruleCases, "cbd-cases-terraform must run the whole CBD recovery test under terraform",
		inJob(tfJob, ".tools/cli/terraform-${{ matrix.terraform }}/terraform", ".tools/cli/terraform-1.15.5/terraform")},
	{"the cases use another CLI version", ruleCases, "cbd-cases-terraform must run the whole CBD recovery test under terraform",
		inJob(tfJob, ".tools/cli/terraform-${{ matrix.terraform }}/terraform", ".tools/cli/terraform-1.17.3/terraform")},
	{"L2: the cases by name, which drops a renamed one", ruleCases, "cbd-cases-terraform must run the whole CBD recovery test under terraform",
		inJob(tfJob, "-run '"+cbdGateRun+"' -v", "-run '"+cbdGateRun+"/^(cluster|network)$/^fixed-token$/^(dependent-fails|sigint)$' -v")},
	{"failures ignored", ruleCases, "cbd-cases-terraform must run the whole CBD recovery test under terraform",
		inJob(tfJob, " | tee \"$RUNNER_TEMP/cbd-recovery-terraform.log\"\n", " | tee \"$RUNNER_TEMP/cbd-recovery-terraform.log\" || true\n")},
	{"cached results", ruleCases, "cbd-cases-terraform must run the whole CBD recovery test under terraform", inJob(tfJob, " -v -count=1 2>&1", " -v 2>&1")},
	{"another checker", ruleCount, "verify-cbd-recovery must check the terraform log's digest", inJob(cbdGateJob, gateTFChecker, "          true \"$RUNNER_TEMP/cbd-recovery-terraform.zip\"\n")},
	{"a check without the digest", ruleCount, "verify-cbd-recovery must check the terraform log's digest",
		inJob(cbdGateJob, gateTFChecker, "          \"$RUNNER_TEMP/cbdgate\" \"$RUNNER_TEMP/cbd-recovery-terraform.zip\"\n")},
	{"the cases twice", ruleSteps, "cbd-cases-terraform has two steps that run the cases under terraform",
		inJob(tfJob, gateUpload, gateTerraformRun+"        shell: bash\n        working-directory: tagged\n        run: |\n          set -euo pipefail\n          cli=\"$GITHUB_WORKSPACE/.tools/cli/terraform-${{ matrix.terraform }}/terraform\"\n"+gateUpload)},
	{"OpenTofu missing", ruleSteps, "cbd-cases-tofu has no step that would install tofu", inJob(tofuJob, gateTofuInstall, "")},
	{"no upload", ruleSteps, "cbd-cases-terraform has no step that would upload the log",
		inJob(tfJob, "      - id: upload\n        uses: actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9  # v7.0.2\n        with:\n"+
			"          name: cbd-recovery-terraform-log\n          path: ${{ runner.temp }}/cbd-recovery-terraform.log\n          if-no-files-found: error\n", "")},
}

func gateWorkflows(t *testing.T, c cbdGateCase) map[string]string {
	t.Helper()
	workflows := releaseSigningTestWorkflows(t)
	workflows["release-dispatch.yml"] = c.edit(t, workflows["release-dispatch.yml"])
	return workflows
}

// TestCBDRecoveryGateRefusesEachMissingProperty removes each property of the
// gate's jobs, and the dispatcher check must refuse it with that property's
// message.
func TestCBDRecoveryGateRefusesEachMissingProperty(t *testing.T) {
	for _, c := range slices.Concat(cbdGateCases, runnerCases(), cbdGateOverlapCases) {
		t.Run(c.name, func(t *testing.T) {
			err := validateProtectedReleaseSigning(gateWorkflows(t, c))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("validateProtectedReleaseSigning() error = %v, want %q", err, c.want)
			}
		})
	}
}

// TestCBDRecoveryGateRulesAreEachNeeded switches off each case's rule. The
// edit must then pass, so the rule is what refuses it, and every rule has an
// edit only it refuses.
func TestCBDRecoveryGateRulesAreEachNeeded(t *testing.T) {
	covered := map[string]bool{}
	for _, c := range slices.Concat(cbdGateCases, runnerCases()) {
		covered[c.rule] = true
		t.Run(c.name, func(t *testing.T) {
			workflows := gateWorkflows(t, c)
			dispatch := workflows["release-dispatch.yml"]
			var err error
			if c.rule == ruleSigning {
				err = cbdGateNeeded("release-dispatch.yml", dispatch, "build-signed-artifacts", c.rule)
			} else {
				err = cbdGateRules("release-dispatch.yml", dispatch, workflows["ci.yml"], c.rule)
			}
			if c.rule == ruleJob {
				// Without its job there's nothing else to check, so with the
				// rule off it is refused for a missing step list.
				if err == nil || strings.Contains(err.Error(), "is missing") {
					t.Fatalf("with %q off, error = %v, want another rule to report the missing job", c.rule, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("with %q off, the edit is still refused: %v", c.rule, err)
			}
		})
	}
	for _, rule := range cbdGateAllRules {
		if !covered[rule] {
			t.Errorf("no case removes the %q property", rule)
		}
	}
}

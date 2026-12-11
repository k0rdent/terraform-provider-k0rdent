package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

const (
	secretsAudit      = "secrets"
	workflowAudit     = "workflows"
	workflowAuditTool = "zizmor"
	osvAudit          = "osv-scanner"
	gosecAudit        = "gosec"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, out, errOut io.Writer) int {
	if len(args) > 0 && args[0] == "observe-test-hcl" {
		if err := observeHCL(os.Getenv(captureEnv), args[1:]); err != nil {
			fmt.Fprintln(errOut, "test HCL:", err)
			return 1
		}
		return 0
	}
	if len(args) == 0 || !slices.Contains([]string{secretsAudit, workflowAudit, osvAudit, gosecAudit, repoAdvisoryAudit, "test-hcl", "provider-lint", "examples-lint", "install-cli"}, args[0]) {
		fmt.Fprintln(errOut, "usage: repoaudit workflows [options] | secrets [--staged | --range BASE..HEAD] | osv-scanner [--test] | gosec BASE_DIRECTORY | repo-advisories [DIRECTORY] | test-hcl <terraform> <terrafmt> | provider-lint <tfproviderlint> | examples-lint <tflint> | install-cli terraform|tofu VERSION")
		return 2
	}
	name, options := args[0], args[1:]
	sys := auditSystem{stdout: out, stderr: errOut}
	code, err := sys.run(name, options)
	if err != nil {
		label := name
		if name == workflowAudit {
			label = workflowAuditTool
		}
		fmt.Fprintf(errOut, "%s: %v\n", label, err)
	}
	return code
}

type auditSystem struct {
	root, temp, cargoHome string
	stdout, stderr        io.Writer
}

func (a auditSystem) run(name string, args []string) (int, error) {
	failure := 1
	if name == secretsAudit {
		failure = 2
	}
	dir, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return failure, errors.New("not in a git repository")
	}
	a.root = strings.TrimRight(string(dir), "\n")
	var cleanup string
	if name == workflowAudit {
		var cacheDir, parent string
		cacheDir, err = os.UserCacheDir()
		if err == nil {
			parent, a.temp, a.cargoHome, err = newZizmorBuildDir(cacheDir)
		}
		cleanup = parent
	} else {
		a.temp, err = os.MkdirTemp("", "repoaudit.")
		cleanup = a.temp
	}
	if err != nil {
		return failure, err
	}
	defer os.RemoveAll(cleanup)
	switch name {
	case secretsAudit:
		return a.secrets(args)
	case osvAudit:
		return a.osv(args)
	case gosecAudit:
		return a.gosec(args)
	case repoAdvisoryAudit:
		return a.repositoryAdvisories(args)
	case "test-hcl":
		return a.testHCL(args)
	case "provider-lint":
		return a.providerLint(args)
	case "examples-lint":
		return a.examplesLint(args)
	case "install-cli":
		return a.installCLI(args)
	}
	return a.invokeAudit(workflowAuditTool, append(append([]string{"--strict-collection", "--no-progress"}, args...), ".")...)
}

func (a auditSystem) secrets(args []string) (int, error) {
	flags, err := a.secretArgs(args)
	if err != nil {
		return 2, err
	}
	code, err := a.invokeAudit("gitleaks", append(flags, "--config", filepath.Join(a.root, ".gitleaks.toml"), "--redact", "--no-banner", "--exit-code", "1")...)
	if err != nil {
		return 2, err
	}
	switch code {
	case 0:
		fmt.Fprintln(a.stdout, "secrets: no findings")
		return 0, nil
	case 1:
		return 1, errors.New("gitleaks found something. If it is a test value, add a narrow allowlist to .gitleaks.toml")
	default:
		return 2, fmt.Errorf("gitleaks failed with exit code %d", code)
	}
}

func (a auditSystem) secretArgs(args []string) ([]string, error) {
	if len(args) == 0 || args[0] == "" {
		tree := filepath.Join(a.temp, "tree")
		// #nosec G204 -- the fixed prefix flag points to a child of this run's private directory.
		copyIndex := exec.Command("git", "checkout-index", "--all", "--prefix="+tree+string(os.PathSeparator))
		if code, err := a.command(copyIndex); code != 0 || err != nil {
			return nil, errors.New("couldn't copy the tracked files")
		}
		return []string{"dir", tree}, nil
	}
	switch args[0] {
	case "--range":
		if len(args) != 2 {
			return nil, errors.New("--range needs A..B")
		}
		commits, err := a.resolveRange(args[1])
		if err != nil {
			return nil, err
		}
		return []string{"git", "--log-opts=" + commits, "."}, nil
	case "--staged":
		return []string{"git", "--pre-commit", "--staged", "."}, nil
	default:
		return nil, fmt.Errorf("unknown argument %s. See repoaudit secrets usage", args[0])
	}
}

func (a auditSystem) resolveRange(revisions string) (string, error) {
	base, head, ok := strings.Cut(revisions, "..")
	separator := ".."
	if strings.HasPrefix(head, ".") {
		separator, head = "...", head[1:]
	}
	if !ok {
		return "", errors.New("--range needs A..B")
	}
	left, err := a.resolveCommit(base)
	if err != nil {
		return "", err
	}
	right, err := a.resolveCommit(head)
	if err != nil {
		return "", err
	}
	return left + separator + right, nil
}

func (a auditSystem) resolveCommit(revision string) (string, error) {
	if revision == "" {
		revision = "HEAD"
	}
	// #nosec G204 G702 -- Git gets one revision after --end-of-options and verifies it as a commit.
	cmd := exec.Command("git", "rev-parse", "--verify", "--end-of-options", revision+"^{commit}")
	cmd.Dir = a.root
	out, err := cmd.Output()
	if err != nil {
		return "", errors.New("--range endpoints must resolve to Git commits")
	}
	commit := strings.TrimSpace(string(out))
	raw, err := hex.DecodeString(commit)
	if err != nil || (len(raw) != 20 && len(raw) != 32) {
		return "", errors.New("git did not return a full commit ID for --range")
	}
	return commit, nil
}

func (a auditSystem) invokeAudit(tool string, args ...string) (int, error) {
	binary, err := a.install(tool)
	if err != nil {
		return 1, err
	}
	return a.runAudit(binary, args...)
}

func (a auditSystem) runAudit(binary string, args ...string) (int, error) {
	// #nosec G204 G702 -- The caller selects a scanner built in this run's private directory.
	return a.command(exec.Command(binary, args...))
}

func (a auditSystem) command(cmd *exec.Cmd) (int, error) {
	cmd.Dir, cmd.Stdout, cmd.Stderr = a.root, a.stdout, a.stderr
	err := cmd.Run()
	var exited *exec.ExitError
	if errors.As(err, &exited) {
		return exited.ExitCode(), nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

const (
	captureEnv = "K0RDENT_TEST_HCL_CAPTURE"
	runEnv     = "K0RDENT_TEST_HCL_RUN"
	shim       = `#!/bin/sh
"$K0RDENT_TEST_HCL_TOOL" observe-test-hcl "$@" || : > "$K0RDENT_TEST_HCL_CAPTURE/capture.failed"
exec "$K0RDENT_TEST_HCL_CLI" "$@"
`
	fence = "```"
)

var fenceLine = regexp.MustCompile("(?m)^[ \t]*" + fence)

func (a auditSystem) testHCL(args []string) (int, error) {
	if len(args) != 2 {
		return 2, errors.New("test-hcl needs paths to Terraform and terrafmt")
	}
	cli, err := exec.LookPath(args[0])
	if err != nil {
		return 1, err
	}
	tool, err := os.Executable()
	if err != nil {
		return 1, err
	}
	capture := filepath.Join(a.temp, "fixtures")
	if err := os.Mkdir(capture, 0o700); err != nil {
		return 1, err
	}
	proxy := filepath.Join(a.temp, "terraform")
	if err := os.WriteFile(proxy, []byte(shim), 0o700); err != nil { //nolint:gosec // The local Terraform shim must be executable.
		return 1, err
	}
	nonce := rand.Text()
	tests := exec.Command("make", "testacc", "TESTACC_HCL=0", "TF_BIN="+proxy) //nolint:gosec // Run fake acceptance with the Terraform wrapper already in place.
	tests.Env = append(os.Environ(), "ACC_REAL_CONFIRM=", captureEnv+"="+capture, runEnv+"="+nonce,
		"K0RDENT_TEST_HCL_TOOL="+tool, "K0RDENT_TEST_HCL_CLI="+cli)
	code, runErr := a.command(tests)
	checkErr := checkHCL(capture, args[1], nonce, a.stdout)
	if code == 0 && checkErr != nil {
		code = 1
	}
	return code, errors.Join(runErr, checkErr)
}

func observeHCL(capture string, args []string) error {
	if capture == "" {
		return errors.New("fixture capture directory is unset")
	}
	dir := "."
	if len(args) > 0 {
		if path, ok := strings.CutPrefix(args[0], "-chdir="); ok {
			dir = path
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || !isHCL(entry.Name()) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return err
		}
		name := fmt.Sprintf("%x-%s", sha256.Sum256(data), entry.Name())
		if err := captureFile(filepath.Join(capture, name), data); err != nil {
			return err
		}
	}
	return nil
}

func isHCL(name string) bool {
	return strings.HasSuffix(name, ".tf") || strings.HasSuffix(name, ".tfvars") ||
		strings.HasSuffix(name, ".tftest.hcl") || strings.HasSuffix(name, ".tfquery.hcl")
}

func captureFile(name string, data []byte) error {
	file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, writeErr := file.Write(data)
	return errors.Join(writeErr, file.Close())
}

func checkHCL(dir, terrafmt, nonce string, out io.Writer) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return errors.New("acceptance rendered no HCL")
	}
	marker := []byte("\n# k0rdent-sdk-import " + nonce + "\n")
	generated, checked := 0, 0
	var failures []error
	for _, entry := range entries {
		if entry.Name() == "capture.failed" {
			failures = append(failures, errors.New("could not capture every Terraform fixture"))
			continue
		}
		sdk, err := checkFile(filepath.Join(dir, entry.Name()), terrafmt, marker)
		if sdk {
			generated++
		}
		checked++
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", entry.Name(), err))
		}
	}
	fmt.Fprintf(out, "Checked %d distinct Terraform fixture files, including %d with SDK-generated import blocks.\n", checked, generated)
	return errors.Join(failures...)
}

func checkFile(path, terrafmt string, marker []byte) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	authored, trailer, generated := bytes.Cut(data, marker)
	if generated && (!strings.HasSuffix(path, "-terraform_plugin_test.tf") || !isSDKImport(trailer)) {
		return true, errors.New("unexpected content after the SDK import boundary")
	}
	if fenceLine.Match(authored) {
		return generated, errors.New("a fixture fence would truncate the terrafmt input")
	}
	fenced := append([]byte(fence+"hcl\n"), authored...)
	if !bytes.HasSuffix(fenced, []byte("\n")) {
		fenced = append(fenced, '\n')
	}
	fenced = append(fenced, fence+"\n"...)
	format := exec.Command(terrafmt, "diff", "--check", "--quiet") //nolint:gosec // Make installs the pinned terrafmt binary.
	format.Stdin = bytes.NewReader(fenced)
	if err := format.Run(); err != nil {
		return generated, fmt.Errorf("terrafmt rejected the authored fixture: %w", err)
	}
	return generated, nil
}

func isSDKImport(trailer []byte) bool {
	file, diags := hclsyntax.ParseConfig(trailer, "sdk-import.tf", hcl.InitialPos)
	if diags.HasErrors() {
		return false
	}
	body, ok := file.Body.(*hclsyntax.Body)
	if !ok || len(body.Blocks) != 1 || len(body.Attributes) != 0 {
		return false
	}
	block := body.Blocks[0]
	attrs := block.Body.Attributes
	return block.Type == "import" && len(block.Labels) == 0 && len(block.Body.Blocks) == 0 &&
		len(attrs) == 2 && attrs["to"] != nil && (attrs["id"] != nil || attrs["identity"] != nil)
}

func (a auditSystem) providerLint(args []string) (int, error) {
	if len(args) != 1 {
		return 2, errors.New("provider-lint needs the path to tfproviderlint")
	}
	command := exec.Command(args[0], "-json", "./...") //nolint:gosec // The Make target installs the pinned analyzer.
	command.Dir = a.root
	var stderr bytes.Buffer
	command.Stderr = &stderr
	raw, err := command.Output()
	if err != nil {
		return 2, fmt.Errorf("run tfproviderlint: %w", err)
	}
	if stderr.Len() != 0 {
		return 2, fmt.Errorf("load tfproviderlint packages: %s", strings.TrimSpace(stderr.String()))
	}
	var packages map[string]map[string][]providerFinding
	if err := json.Unmarshal(raw, &packages); err != nil {
		return 2, fmt.Errorf("read tfproviderlint report: %w", err)
	}
	if packages == nil {
		return 2, errors.New("tfproviderlint returned an empty report")
	}
	findings := map[providerFinding]string{}
	for _, rules := range packages {
		for rule, matches := range rules {
			for _, finding := range matches {
				findings[finding] = rule
			}
		}
	}
	return a.checkProviderFindings(findings)
}

type providerFinding struct {
	Position string `json:"posn"`
	Message  string `json:"message"`
}

func (a auditSystem) checkProviderFindings(findings map[providerFinding]string) (int, error) {
	failures := []string{}
	for finding, rule := range findings {
		position := strings.TrimPrefix(finding.Position, a.root+string(os.PathSeparator))
		if !a.acceptProviderFinding(rule, position) {
			failures = append(failures, position+": "+finding.Message)
		}
	}
	slices.Sort(failures)
	for _, failure := range failures {
		fmt.Fprintln(a.stdout, failure)
	}
	fmt.Fprintf(a.stdout, "tfproviderlint: %d native findings, %d documented, %d new.\n",
		len(findings), len(findings)-len(failures), len(failures))
	if len(failures) != 0 {
		return 1, errors.New("review the new findings")
	}
	return 0, nil
}

func (a auditSystem) acceptProviderFinding(rule, position string) bool {
	expected, ok := providerLintExceptions[rule+" "+position]
	if !ok {
		return false
	}
	file, location, _ := strings.Cut(position, ":")
	line, _, _ := strings.Cut(location, ":")
	lineNumber, err := strconv.Atoi(line)
	if err != nil || lineNumber <= 0 {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(a.root, file))
	if err != nil {
		return false
	}
	lines := strings.Split(string(raw), "\n")
	return lineNumber <= len(lines) && strings.TrimSpace(lines[lineNumber-1]) == expected
}

const panicOnError = "panic(err)"

var providerLintExceptions = map[string]string{
	"AT004 internal/acceptance/plan_fake_test.go:36:58":        "writeFile(t, filepath.Join(dir, \"main.tf\"), fmt.Sprintf(`terraform {",
	"AT004 internal/provider/apierr.go:83:37":                  "redactDiagnosticText(fmt.Sprintf(\"The platform answered %s, content type %s, which this provider \"+",
	"AT004 internal/provider/cluster_create_timeout.go:30:4":   "\"`keep`, the create returns an error and Terraform taints the cluster. With `keep`, the provider \" +",
	"AT004 internal/provider/cluster_upgrade.go:723:5":         "\"cluster stays `updating` until the platform's reconciler settles it, so this provider \"+",
	"AT004 internal/provider/provider.go:93:45":                "\"project lives in. `\" + globalRegion + \"` is the control-plane tier, which the provider \" +",
	"AT004 internal/provider/resource_instance_group.go:105:4": "\"Kubernetes control plane.\\n\\nRequires `region` and `project`, on the provider \" +",
	"AT004 internal/provider/resource_project.go:105:5":        "\"Unique inside its organization. Omit it and the provider \" +",
	"AT004 internal/provider/resource_project.go:131:6":        "\"`hosts_projects`. A project's region can't change, so changing this, or the provider \" +",
	"R009 internal/provider/busy_conflict.go:68:3":             "panic(fmt.Sprintf(\"%s is not decided as waiting out an unsettled 409\", operation))",
	"R009 internal/provider/transport.go:50:3":                 "panic(\"the client has no operation \" + id)",
	"R009 internal/tools/fakeapi/churn_test.go:17:4":           panicOnError,
	"R009 internal/tools/fakeapi/main.go:1514:3":               "panic(\"the fake refuses to settle a cluster failed from active under the same execution\")",
	"R009 internal/tools/fakeapi/projects.go:185:3":            panicOnError,
	"R009 internal/tools/fakeapi/run_guard_test.go:61:3":       panicOnError,
	"R009 internal/tools/fakeapi/serviceaccounts.go:525:3":     panicOnError,
	"R009 internal/tools/fakeapi/webhooks.go:330:3":            panicOnError,
	"R009 internal/tools/fakeapi/webhooks.go:338:3":            panicOnError,
}

func (a auditSystem) examplesLint(args []string) (int, error) {
	if len(args) != 1 {
		return 2, errors.New("examples-lint needs the path to tflint")
	}
	config := filepath.Join(a.temp, "tflint.hcl")
	if err := os.WriteFile(config, []byte(`plugin "terraform" { enabled = true }`), 0o600); err != nil {
		return 2, err
	}
	command := exec.Command(args[0], "--recursive", "--format=json", "--config="+config) //nolint:gosec // The Make target installs the pinned analyzer and the configuration is created here.
	command.Dir = filepath.Join(a.root, "examples")
	command.Stderr = a.stderr
	raw, err := command.Output()
	var failed *exec.ExitError
	if err != nil && (!errors.As(err, &failed) || failed.ExitCode() != 2) {
		return 2, fmt.Errorf("run tflint: %w", err)
	}
	return a.checkExampleFindings(raw)
}

type exampleFinding struct {
	Rule struct {
		Name string `json:"name"`
	} `json:"rule"`
	Message string `json:"message"`
	Range   struct {
		Filename string `json:"filename"`
	} `json:"range"`
}

func (a auditSystem) checkExampleFindings(raw []byte) (int, error) {
	var report struct {
		Issues []exampleFinding  `json:"issues"`
		Errors []json.RawMessage `json:"errors"`
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		return 2, fmt.Errorf("read tflint report: %w", err)
	}
	if report.Issues == nil || len(report.Errors) != 0 {
		return 2, fmt.Errorf("incomplete examples scan: %s", raw)
	}
	newFindings := 0
	for _, finding := range report.Issues {
		sample := strings.TrimPrefix(filepath.ToSlash(finding.Range.Filename), "examples/")
		if _, suffix, found := strings.Cut(sample, "/examples/"); found {
			sample = suffix
		}
		if !exampleLintException(sample, finding.Rule.Name, finding.Message) {
			fmt.Fprintf(a.stdout, "examples/%s: %s: %s\n", sample, finding.Rule.Name, finding.Message)
			newFindings++
		}
	}
	fmt.Fprintf(a.stdout, "tflint: %d native findings, %d documented, %d new.\n",
		len(report.Issues), len(report.Issues)-newFindings, newFindings)
	if newFindings != 0 {
		return 1, errors.New("review the new findings")
	}
	return 0, nil
}

func exampleLintException(path, rule, message string) bool {
	area, _, _ := strings.Cut(path, "/")
	copiedSnippet := false
	switch area {
	case "actions", "data-sources", "ephemeral-resources", "list-resources", "provider", "resources":
		copiedSnippet = true
	case "demo", "live", "walkthrough":
	default:
		return false
	}
	switch rule {
	case "terraform_standard_module_structure":
		return true
	case "terraform_required_version":
		return copiedSnippet
	case "terraform_required_providers":
		if message == "Missing version constraint for provider \"k0rdent\" in `required_providers`" {
			return true
		}
		return path == "ephemeral-resources/k0rdent_cluster_kubeconfig/ephemeral-resource.tf" &&
			(message == "Missing version constraint for provider \"helm\" in `required_providers`" ||
				message == "Missing version constraint for provider \"kubernetes\" in `required_providers`")
	case "terraform_unused_declarations":
		return unusedExampleReads[path+"\t"+message]
	}
	return false
}

var unusedExampleReads = map[string]bool{
	"data-sources/k0rdent_cluster_types/data-source.tf\tdata \"k0rdent_cluster_types\" \"all\" is declared but not used":                          true,
	"data-sources/k0rdent_instances/data-source.tf\tdata \"k0rdent_instances\" \"trainers_running\" is declared but not used":                     true,
	"data-sources/k0rdent_kubernetes_clusters/data-source.tf\tdata \"k0rdent_kubernetes_clusters\" \"training\" is declared but not used":         true,
	"data-sources/k0rdent_networks/data-source.tf\tdata \"k0rdent_networks\" \"mine\" is declared but not used":                                   true,
	"data-sources/k0rdent_project/data-source.tf\tprovider \"k0rdent\" with alias \"shared\" is declared but not used":                            true,
	"data-sources/k0rdent_projects/data-source.tf\tdata \"k0rdent_projects\" \"ml\" is declared but not used":                                     true,
	"data-sources/k0rdent_security_group/data-source.tf\tdata \"k0rdent_effective_security_groups\" \"vpc\" is declared but not used":             true,
	"data-sources/k0rdent_security_groups/data-source.tf\tdata \"k0rdent_security_groups\" \"mine\" is declared but not used":                     true,
	"data-sources/k0rdent_security_groups/data-source.tf\tdata \"k0rdent_security_groups\" \"ml\" is declared but not used":                       true,
	"data-sources/k0rdent_share_types/data-source.tf\tdata \"k0rdent_share_types\" \"eu\" is declared but not used":                               true,
	"data-sources/k0rdent_vpc_peerings/data-source.tf\tdata \"k0rdent_vpc_peerings\" \"training\" is declared but not used":                       true,
	"data-sources/k0rdent_vpcs/data-source.tf\tdata \"k0rdent_vpcs\" \"settling\" is declared but not used":                                       true,
	"data-sources/k0rdent_webhook_subscription/data-source.tf\tdata \"k0rdent_webhook_subscription\" \"cluster_events\" is declared but not used": true,
	"walkthrough/full/main.tf\tdata \"k0rdent_network\" \"this\" is declared but not used":                                                        true,
	"walkthrough/full/main.tf\tdata \"k0rdent_organization\" \"this\" is declared but not used":                                                   true,
	"walkthrough/full/main.tf\tdata \"k0rdent_regions\" \"all\" is declared but not used":                                                         true,
	"walkthrough/full/main.tf\tdata \"k0rdent_subnets\" \"this\" is declared but not used":                                                        true,
	"walkthrough/look/main.tf\tdata \"k0rdent_address_pool\" \"each\" is declared but not used":                                                   true,
	"walkthrough/look/main.tf\tdata \"k0rdent_cluster_type\" \"each\" is declared but not used":                                                   true,
	"walkthrough/look/main.tf\tdata \"k0rdent_cluster_type_version\" \"newest\" is declared but not used":                                         true,
	"walkthrough/look/main.tf\tdata \"k0rdent_effective_security_groups\" \"each\" is declared but not used":                                      true,
	"walkthrough/look/main.tf\tdata \"k0rdent_instance\" \"each\" is declared but not used":                                                       true,
	"walkthrough/look/main.tf\tdata \"k0rdent_instance_group\" \"each\" is declared but not used":                                                 true,
	"walkthrough/look/main.tf\tdata \"k0rdent_network\" \"each\" is declared but not used":                                                        true,
	"walkthrough/look/main.tf\tdata \"k0rdent_organization\" \"this\" is declared but not used":                                                   true,
	"walkthrough/look/main.tf\tdata \"k0rdent_project\" \"this\" is declared but not used":                                                        true,
	"walkthrough/look/main.tf\tdata \"k0rdent_security_group\" \"each\" is declared but not used":                                                 true,
	"walkthrough/look/main.tf\tdata \"k0rdent_share_type\" \"each\" is declared but not used":                                                     true,
	"walkthrough/look/main.tf\tdata \"k0rdent_subnet\" \"each\" is declared but not used":                                                         true,
	"walkthrough/look/main.tf\tdata \"k0rdent_vpc\" \"each\" is declared but not used":                                                            true,
	"walkthrough/look/main.tf\tdata \"k0rdent_vpc_peering\" \"each\" is declared but not used":                                                    true,
	"walkthrough/look/main.tf\tdata \"k0rdent_webhook_subscription\" \"each\" is declared but not used":                                           true,
}

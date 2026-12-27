package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

const (
	secretsAudit      = "secrets"
	workflowAudit     = "workflows"
	workflowAuditTool = "zizmor"
	osvAudit          = "osv-scanner"
	gosecAudit        = "gosec"
	providerGosec     = "provider-gosec"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, out, errOut io.Writer) int {
	if len(args) == 0 {
		return auditUsage(errOut)
	}
	name, options := args[0], args[1:]
	sys := auditSystem{stdout: out, stderr: errOut}
	var code int
	var err error
	switch name {
	case "observe-test-hcl":
		name = "test HCL"
		err = observeHCL(os.Getenv(captureEnv), options)
		code = statusFor(err)
	case "zizmor-clean":
		if len(options) != 0 {
			return auditUsage(errOut)
		}
		err = cleanZizmorBuilds()
		code = statusFor(err)
	default:
		method, ok := auditCommands[name]
		if !ok {
			return auditUsage(errOut)
		}
		code, err = sys.run(name, options, method)
	}
	if err != nil {
		fmt.Fprintf(errOut, "%s: %v\n", auditLabel(name), err)
	}
	return code
}

func statusFor(err error) int {
	if err != nil {
		return 1
	}
	return 0
}

func auditLabel(name string) string {
	if name == workflowAudit {
		return workflowAuditTool
	}
	return name
}

func auditUsage(out io.Writer) int {
	fmt.Fprintln(out, "usage: repoaudit workflows [options] | zizmor-clean | secrets [--staged | --range BASE..HEAD] | osv-scanner [--test] | gosec BASE_DIRECTORY | provider-gosec | repo-advisories [DIRECTORY] | test-hcl <terraform> | test-hcl-static <terrafmt> | provider-lint <tfproviderlint> BASE_DIRECTORY | examples-lint <tflint> BASE_DIRECTORY | install-cli terraform|tofu VERSION")
	return 2
}

var auditCommands = map[string]func(auditSystem, []string) (int, error){
	secretsAudit:      auditSystem.secrets,
	osvAudit:          auditSystem.osv,
	gosecAudit:        auditSystem.gosec,
	providerGosec:     auditSystem.providerGosec,
	repoAdvisoryAudit: auditSystem.repositoryAdvisories,
	"test-hcl":        auditSystem.testHCL,
	"test-hcl-static": auditSystem.staticHCL,
	"provider-lint":   auditSystem.providerLint,
	"examples-lint":   auditSystem.examplesLint,
	"install-cli":     auditSystem.installCLI,
	workflowAudit:     auditSystem.workflows,
}

type auditSystem struct {
	root, temp, cargoHome string
	stdout, stderr        io.Writer
	archiveClient         *http.Client
}

func (a auditSystem) run(name string, args []string, command func(auditSystem, []string) (int, error)) (int, error) {
	failure := 1
	if name == secretsAudit {
		failure = 2
	}
	dir, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return failure, errors.New("not in a git repository")
	}
	a.root = strings.TrimRight(string(dir), "\n")
	cleanup, err := a.prepare(name)
	if err != nil {
		return failure, err
	}
	defer func() {
		if err := cleanup(); err != nil {
			fmt.Fprintf(a.stderr, "couldn't remove this run's files: %v\n", err)
		}
	}()
	return command(a, args)
}

func (a *auditSystem) prepare(name string) (func() error, error) {
	if name != workflowAudit {
		dir, err := os.MkdirTemp("", "repoaudit.")
		a.temp = dir
		return func() error { return os.RemoveAll(dir) }, err
	}
	cache, err := zizmorCacheDir()
	if err != nil {
		return nil, err
	}
	build, err := newZizmorBuildDir(cache)
	a.temp, a.cargoHome = build.dir, build.cargoHome
	for _, warning := range build.warnings {
		fmt.Fprintln(a.stderr, warning)
	}
	return build.remove, err
}

func (a auditSystem) secrets(args []string) (int, error) {
	scan, err := a.secretArgs(args)
	if err != nil {
		return 2, err
	}
	binary, err := a.install("gitleaks")
	if err != nil {
		return 2, err
	}
	flags := scan.args(a.root)
	// #nosec G204 G702 -- install provides pinned gitleaks. secretScan fixes the scan flags and uses either the private export directory or a range made of checked full hex commit IDs.
	code, err := a.runAudit(exec.CommandContext(context.Background(), binary.path, flags...))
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

type secretScan struct {
	tree, commitRange string
	staged            bool
}

func (s secretScan) args(root string) []string {
	var args []string
	switch {
	case s.staged:
		args = []string{"git", "--pre-commit", "--staged", "."}
	case s.commitRange != "":
		args = []string{"git", "--log-opts=" + s.commitRange, "."}
	default:
		args = []string{"dir", s.tree}
	}
	return append(args, "--config", filepath.Join(root, ".gitleaks.toml"), "--redact", "--no-banner", "--exit-code", "1")
}

func (a auditSystem) secretArgs(args []string) (secretScan, error) {
	if firstArg(args) == "" {
		return a.exportTracked()
	}
	switch args[0] {
	case "--range":
		if len(args) != 2 {
			return secretScan{}, errors.New("--range needs A..B")
		}
		commits, err := a.resolveRange(args[1])
		if err != nil {
			return secretScan{}, err
		}
		return secretScan{commitRange: commits}, nil
	case "--staged":
		return secretScan{staged: true}, nil
	default:
		return secretScan{}, fmt.Errorf("unknown argument %s. See repoaudit secrets usage", args[0])
	}
}

func (a auditSystem) exportTracked() (secretScan, error) {
	tree := filepath.Join(a.temp, "tree")
	// #nosec G204 -- Pin checks the selected Git path is an absolute regular file. The checkout prefix is one value pointing to this run’s private export directory.
	copyIndex := exec.Command("git", "checkout-index", "--all", "--prefix="+tree+string(os.PathSeparator))
	if err := execpath.Pin(copyIndex); err != nil {
		return secretScan{}, err
	}
	copyIndex.Dir = a.root
	if code, err := a.command(copyIndex); code != 0 || err != nil {
		return secretScan{}, errors.New("couldn't copy the tracked files")
	}
	return secretScan{tree: tree}, nil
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
	// #nosec G204 G702 -- Pin checks the selected Git path is an absolute regular file. Git resolves one revision after --end-of-options to a commit and its returned ID is hex-checked.
	cmd := exec.Command("git", "rev-parse", "--verify", "--end-of-options", revision+"^{commit}")
	if err := execpath.Pin(cmd); err != nil {
		return "", err
	}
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

func (a auditSystem) workflows(args []string) (int, error) {
	flags, err := workflowAuditArgs(args)
	if err != nil {
		return 2, err
	}
	binary, err := a.install(workflowAuditTool)
	if err != nil {
		return 1, err
	}
	// #nosec G204 -- install provides the pinned workflow scanner. workflowAuditArgs admits only enumerated switches and format values and fixes the input directory.
	return a.runAudit(exec.CommandContext(context.Background(), binary.path, flags...))
}

func workflowAuditArgs(options []string) ([]string, error) {
	flags := []string{"--strict-collection", "--no-progress"}
	for _, option := range options {
		switch option {
		case "--offline", "--no-online-audits", "--verbose", "-v", "-vv",
			"--format=plain", "--format=json", "--format=sarif", "--format=github":
			flags = append(flags, option)
		default:
			return nil, fmt.Errorf("unsupported workflow audit option %q", option)
		}
	}
	return append(flags, "."), nil
}

func (a auditSystem) runAudit(cmd *exec.Cmd) (int, error) {
	if err := execpath.CheckBuilt(cmd.Path); err != nil {
		return 2, err
	}
	return a.command(cmd)
}

func (a auditSystem) command(cmd *exec.Cmd) (int, error) {
	if cmd.Dir == "" {
		cmd.Dir = a.root
	}
	cmd.Stdout, cmd.Stderr = a.stdout, a.stderr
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
	// The old CLI accepted a second formatter path. Formatting now uses HCL
	// directly, so existing invocations can drop that argument.
	if len(args) < 1 || len(args) > 2 {
		return 2, errors.New("test-hcl needs the path to Terraform")
	}
	cli, resolveErr := execpath.Resolve(args[0])
	if resolveErr != nil {
		return 1, resolveErr
	}
	tool, executableErr := os.Executable()
	if executableErr != nil {
		return 1, executableErr
	}
	capture := filepath.Join(a.temp, "fixtures")
	if err := os.Mkdir(capture, 0o700); err != nil {
		return 1, err
	}
	if err := writeTerraformShim(a.temp); err != nil {
		return 1, err
	}
	nonce := rand.Text()
	// The shim runs the CLI resolved above. An empty VERIFIED_CLI_DIR stops the
	// nested make putting that CLI's directory back in front of the shim.
	tests := exec.Command("make", "testacc", "TESTACC_HCL=0", "TF_BIN=terraform", "VERIFIED_CLI_DIR=")
	if pinErr := execpath.Pin(tests); pinErr != nil {
		return 1, pinErr
	}
	tests.Env = append(os.Environ(), "PATH="+a.temp+string(os.PathListSeparator)+os.Getenv("PATH"), "ACC_REAL_CONFIRM=", captureEnv+"="+capture, runEnv+"="+nonce,
		"K0RDENT_TEST_HCL_TOOL="+tool, "K0RDENT_TEST_HCL_CLI="+cli)
	code, runErr := a.command(tests)
	checkErr := checkHCL(capture, nonce, a.stdout)
	if code == 0 && checkErr != nil {
		code = 1
	}
	return code, errors.Join(runErr, checkErr)
}

func writeTerraformShim(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	file, err := root.OpenFile("terraform", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	// The shim is executable only after all its contents have been written.
	_, err = io.WriteString(file, shim)
	if err == nil {
		err = file.Chmod(0o700)
	}
	return errors.Join(err, file.Close())
}

func observeHCL(capture string, args []string) error {
	if capture == "" {
		return errors.New("fixture capture directory is unset")
	}
	dir, ok := strings.CutPrefix(firstArg(args), "-chdir=")
	if !ok {
		dir = "."
	}
	source, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer source.Close()
	entries, err := fs.ReadDir(source.FS(), ".")
	if err != nil {
		return err
	}
	destination, err := os.OpenRoot(capture)
	if err != nil {
		return err
	}
	defer destination.Close()
	for _, entry := range entries {
		if entry.IsDir() || !isHCL(entry.Name()) {
			continue
		}
		if err := copyFixture(source, destination, entry.Name()); err != nil {
			return err
		}
	}
	return nil
}

func firstArg(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
}

func copyFixture(source, destination *os.Root, name string) error {
	data, err := source.ReadFile(name)
	if err != nil {
		return err
	}
	return captureFile(destination, fmt.Sprintf("%x-%s", sha256.Sum256(data), name), data)
}

func isHCL(name string) bool {
	return strings.HasSuffix(name, ".tf") || strings.HasSuffix(name, ".tfvars") ||
		strings.HasSuffix(name, ".tftest.hcl") || strings.HasSuffix(name, ".tfquery.hcl")
}

func captureFile(root *os.Root, name string, data []byte) error {
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, writeErr := file.Write(data)
	return errors.Join(writeErr, file.Close())
}

func checkHCL(dir, nonce string, out io.Writer) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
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
		sdk, err := checkFile(root, entry.Name(), marker)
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

func checkFile(root *os.Root, path string, marker []byte) (bool, error) {
	data, err := root.ReadFile(path)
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
	// The fenced formatter normalized line endings before passing HCL to the
	// parser. Keep that input convention for CRLF and a missing final newline.
	var normalized bytes.Buffer
	lines := bufio.NewScanner(bytes.NewReader(authored))
	for lines.Scan() {
		normalized.Write(lines.Bytes())
		normalized.WriteByte('\n')
	}
	if err := lines.Err(); err != nil {
		return generated, fmt.Errorf("couldn't read the authored fixture: %w", err)
	}
	body := normalized.Bytes()
	if _, diags := hclsyntax.ParseConfig(body, filepath.Base(path), hcl.InitialPos); diags.HasErrors() {
		return generated, fmt.Errorf("the authored fixture contains invalid HCL: %s", diags.Error())
	}
	if !bytes.Equal(body, hclwrite.Format(body)) {
		return generated, errors.New("the authored fixture differs from its HCL formatting")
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

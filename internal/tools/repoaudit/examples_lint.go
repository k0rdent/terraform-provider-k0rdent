package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

func (a auditSystem) examplesLint(args []string) (int, error) {
	if len(args) != 2 {
		return 2, fmt.Errorf("examples-lint needs a scanner executable and base directory")
	}
	base := a
	base.root = filepath.Clean(args[1])
	base.temp = filepath.Join(a.temp, "base")
	previous, err := base.scanExamples(args[:1], false)
	if err != nil {
		return 2, fmt.Errorf("base: %w", err)
	}
	current, err := a.scanExamples(args[:1], true)
	if err != nil {
		return 2, err
	}
	return a.checkExampleFindings(current, previous)
}

func (a auditSystem) scanExamples(args []string, checkDirectives bool) ([]exampleFindingIdentity, error) {
	files, err := exampleTerraformFiles(a.root)
	if err != nil {
		return nil, err
	}
	if checkDirectives {
		if checkErr := checkTFLintDirectives(filepath.Join(a.root, "examples"), files); checkErr != nil {
			return nil, checkErr
		}
	}
	if mkdirErr := os.MkdirAll(a.temp, 0o700); mkdirErr != nil {
		return nil, mkdirErr
	}
	dir, original, err := a.tflintTree(files)
	if err != nil {
		return nil, err
	}
	command, err := a.tflintCommand(args, dir)
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	command.Stderr = &stderr
	raw, err := scannerOutput(command.Output, "tflint", 2)
	if err != nil {
		return nil, fmt.Errorf("%w\n%s", err, &stderr)
	}
	if err := checkTFLintCoverage(files, stderr.String()); err != nil {
		return nil, err
	}
	return exampleFindingIdentities(raw, dir, original)
}

var tflintIgnore = regexp.MustCompile(`tflint-ignore(?:-file)?:`)

func checkTFLintDirectives(dir string, files []string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, name := range files {
		raw, err := root.ReadFile(name)
		if err != nil {
			return err
		}
		if tflintIgnore.Match(raw) {
			return fmt.Errorf("examples/%s: unreviewed TFLint ignore directive", name)
		}
	}
	return nil
}

func checkTFLintCoverage(files []string, log string) error {
	scanned := map[string]bool{}
	for section := range strings.SplitSeq(log, "│ An output to stderr found in ") {
		dir, body, _ := strings.Cut(section, "\n")
		scanned[filepath.ToSlash(dir)] = strings.Contains(body, "[INFO] Initialize new runner for root")
	}
	for _, name := range files {
		if !scanned[path.Dir(name)] {
			return fmt.Errorf("examples/%s: TFLint did not initialize its root runner", name)
		}
	}
	return nil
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

type exampleFindingIdentity struct {
	file, rule, message string
}

func exampleFindingIdentities(raw []byte, dir string, original map[string]string) ([]exampleFindingIdentity, error) {
	var report struct {
		Issues []exampleFinding  `json:"issues"`
		Errors []json.RawMessage `json:"errors"`
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		return nil, fmt.Errorf("read tflint report: %w", err)
	}
	if report.Issues == nil || len(report.Errors) != 0 {
		return nil, fmt.Errorf("incomplete examples scan: %s", raw)
	}
	var findings []exampleFindingIdentity
	for _, finding := range report.Issues {
		sample, err := exampleFindingPath(dir, finding.Range.Filename)
		if err != nil {
			return nil, err
		}
		if source, staged := original[sample]; staged {
			sample = source
		}
		if !registryLintException(sample, finding.Rule.Name, finding.Message) {
			findings = append(findings, exampleFindingIdentity{sample, finding.Rule.Name, finding.Message})
		}
	}
	return findings, nil
}

func registryLintException(file, rule, message string) bool {
	group, _, _ := strings.Cut(file, "/")
	if group == "data-sources" && rule == "terraform_unused_declarations" && strings.HasPrefix(message, `data "`) {
		return true
	}
	switch group {
	case "resources", "data-sources", "actions", "ephemeral-resources", "list-resources", "provider", "functions":
		switch rule {
		case "terraform_standard_module_structure", "terraform_required_providers", "terraform_required_version":
			return true
		}
	}
	return false
}

func (a auditSystem) checkExampleFindings(current, previous []exampleFindingIdentity) (int, error) {
	type key struct{ dir, rule, message string }
	expected := make(map[key]int)
	for _, finding := range previous {
		expected[key{path.Dir(finding.file), finding.rule, finding.message}]++
	}
	newFindings := 0
	for _, finding := range current {
		identity := key{path.Dir(finding.file), finding.rule, finding.message}
		expected[identity]--
		if expected[identity] < 0 {
			fmt.Fprintf(a.stdout, "examples/%s: %s: %s (1 new)\n", finding.file, finding.rule, finding.message)
			newFindings++
		}
	}
	if newFindings != 0 {
		return 1, fmt.Errorf("%d new TFLint findings in examples", newFindings)
	}
	return 0, nil
}

func exampleFindingPath(root, name string) (string, error) {
	prefix := filepath.ToSlash(root) + "/"
	name = strings.TrimPrefix(filepath.ToSlash(name), prefix)
	if !fs.ValidPath(name) || name == "." {
		return "", fmt.Errorf("invalid tflint example path: %s", name)
	}
	return name, nil
}

func exampleTerraformFiles(root string) ([]string, error) {
	var files []string
	dir := os.DirFS(filepath.Join(root, "examples"))
	err := fs.WalkDir(dir, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("examples/%s: symlinks are not allowed", name)
		}
		if entry.Type().IsRegular() && isTerraformFile(name) {
			files = append(files, name)
		}
		return nil
	})
	return files, err
}

func isTerraformFile(name string) bool {
	return strings.HasSuffix(name, ".tf") || strings.HasSuffix(name, ".tf.json") ||
		strings.HasSuffix(name, ".tofu") || strings.HasSuffix(name, ".tofu.json")
}

// TFLint only loads .tf and .tf.json. Copy the examples when OpenTofu
// sources are present and translate the staged paths back in diagnostics.
func (a auditSystem) tflintTree(files []string) (string, map[string]string, error) {
	source := filepath.Join(a.root, "examples")
	original := make(map[string]string)
	names := make(map[string]bool)
	for _, name := range files {
		names[name] = true
	}
	for _, name := range files {
		staged := strings.TrimSuffix(name, ".tofu") + ".tf"
		if base, ok := strings.CutSuffix(name, ".tofu.json"); ok {
			staged = base + ".tf.json"
		} else if !strings.HasSuffix(name, ".tofu") {
			continue
		}
		for names[staged] {
			staged = path.Join(path.Dir(name), "opentofu_"+path.Base(staged))
		}
		names[staged] = true
		original[staged] = name
	}
	if len(original) == 0 {
		return source, original, nil
	}
	dir := filepath.Join(a.temp, "examples")
	if err := os.CopyFS(dir, os.DirFS(source)); err != nil {
		return "", nil, err
	}
	for staged, name := range original {
		if err := os.Rename(filepath.Join(dir, name), filepath.Join(dir, staged)); err != nil {
			return "", nil, err
		}
	}
	return dir, original, nil
}

// Both scanner censuses are sorted for deterministic comparisons.
func missingScanFiles(want, got []string) []string {
	var missing []string
	for _, name := range want {
		if _, ok := slices.BinarySearch(got, name); !ok {
			missing = append(missing, name)
		}
	}
	return missing
}

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/tools/internal/gosecpath"
)

type gosecFinding struct {
	Rule         string `json:"rule_id"`
	File         string
	Line         string
	Code         string
	Severity     string
	Confidence   string
	Details      string
	Suppressions []struct {
		Kind          string
		Justification string
	}
}

type gosecFindingKey struct {
	file, rule, severity, confidence, details, statement string
}

const (
	gosecObservations = 2
	gosecBaseRechecks = 14
)

func (a auditSystem) gosec(args []string) (int, error) {
	if len(args) != 1 || args[0] == "" {
		return 2, errors.New("provide the unpacked Go source of the base revision")
	}
	binary, err := a.install(gosecAudit)
	if err != nil {
		return 2, err
	}
	base := a
	base.root, err = filepath.EvalSymlinks(args[0])
	if err != nil {
		return 2, err
	}
	base.root, err = filepath.Abs(base.root)
	if err != nil {
		return 2, err
	}
	nativeCode, nativeErr := a.gosecWithBinary(binary, base)
	aixCode, aixErr := a.gosecAIX(binary, base)
	return max(nativeCode, aixCode), errors.Join(nativeErr, aixErr)
}

func (a auditSystem) gosecWithBinary(binary installedAudit, base auditSystem) (int, error) {
	before := make(map[gosecFindingKey][]gosecFinding)
	if err := base.observeGosec(binary, gosecObservations, before); err != nil {
		return 2, fmt.Errorf("base scan: %w", err)
	}
	after := make(map[gosecFindingKey][]gosecFinding)
	if err := a.observeGosec(binary, gosecObservations, after); err != nil {
		return 2, fmt.Errorf("current scan: %w", err)
	}
	for rechecks := 0; rechecks < gosecBaseRechecks && (rechecks == 0 || !hasNewGosecFindings(before, after)); rechecks++ {
		if err := a.observeGosec(binary, 1, after); err != nil {
			return 2, fmt.Errorf("repeat current scan: %w", err)
		}
	}
	if hasNewGosecFindings(before, after) {
		fmt.Fprintln(a.stderr, "gosec: checking the base again for intermittent findings")
		rechecks := 0
		for ; rechecks < gosecBaseRechecks && hasNewGosecFindings(before, after); rechecks++ {
			if err := base.observeGosec(binary, 1, before); err != nil {
				return 2, fmt.Errorf("repeat base scan: %w", err)
			}
		}
		fmt.Fprintf(a.stderr, "gosec: %d base rechecks\n", rechecks)
	}
	return a.compareGosec(before, after)
}

func hasNewGosecFindings(before, after map[gosecFindingKey][]gosecFinding) bool {
	for key, findings := range after {
		if len(findings) > len(before[key]) {
			return true
		}
	}
	return false
}

func (a auditSystem) observeGosec(binary installedAudit, scans int, observed map[gosecFindingKey][]gosecFinding) error {
	for range scans {
		findings, err := a.scanGosec(binary)
		if err != nil {
			return err
		}
		current, err := groupGosec(a.root, findings)
		if err != nil {
			return err
		}
		for key, matches := range current {
			if len(matches) > len(observed[key]) {
				observed[key] = matches
			}
		}
	}
	return nil
}

func (a auditSystem) scanGosec(binary installedAudit) ([]gosecFinding, error) {
	return a.scanGosecPackages(binary, gosecNative, []string{"./..."})
}

type gosecScope int

const (
	gosecNative gosecScope = iota
	gosecProvider
	gosecReleaseAIX
)

func (a auditSystem) gosecAIX(binary installedAudit, base auditSystem) (int, error) {
	var compared [2]map[gosecFindingKey][]gosecFinding
	for i, tree := range []auditSystem{base, a} {
		if i == 0 {
			_, statErr := os.Stat(filepath.Join(tree.root, "internal", "tools", "release"))
			if errors.Is(statErr, os.ErrNotExist) {
				continue
			}
			if statErr != nil {
				return 2, fmt.Errorf("locate base release packages for AIX scan: %w", statErr)
			}
		}
		findings, err := tree.scanGosecPackages(binary, gosecReleaseAIX, nil)
		if err != nil {
			return 2, fmt.Errorf("AIX release scan: %w", err)
		}
		compared[i], err = groupGosec(tree.root, findings)
		if err != nil {
			return 2, err
		}
	}
	fmt.Fprintln(a.stdout, "AIX release packages")
	return a.compareGosec(compared[0], compared[1])
}

func (a auditSystem) scanGosecPackages(binary installedAudit, scope gosecScope, packages []string) ([]gosecFinding, error) {
	if binary.name != gosecAudit {
		return nil, errors.New("missing installed gosec scanner")
	}
	var raw bytes.Buffer
	a.stdout = &raw
	args, err := a.gosecArgs(scope, packages)
	if err != nil {
		return nil, err
	}
	alias, release, err := gosecpath.Alias(a.root)
	if err != nil {
		return nil, err
	}
	defer release()

	// #nosec G204 -- install provides the pinned native scanner. gosecArgs fixes the scan flags and validates absolute package paths before making them relative to the scan root.
	cmd := exec.Command(binary.path, args...)
	cmd.Dir = alias
	if scope == gosecReleaseAIX {
		cmd.Env = append(cmd.Environ(), "GOOS=aix", "GOARCH=ppc64", "CGO_ENABLED=0")
	}
	code, err := a.runAudit(cmd)
	if err != nil || (code != 0 && code != 1) {
		return nil, fmt.Errorf("native scanner exited %d: %v", code, err)
	}
	findings, err := decodeGosecReport(raw.Bytes(), code)
	for i, finding := range findings {
		if rel, ok := strings.CutPrefix(finding.File, alias+string(filepath.Separator)); ok && filepath.IsLocal(rel) {
			findings[i].File = filepath.Join(a.root, rel)
		}
	}
	return findings, err
}

func (a auditSystem) gosecArgs(scope gosecScope, packages []string) ([]string, error) {
	args := []string{"-concurrency=1", "-fmt=json"}
	switch scope {
	case gosecNative:
		return append(args, "./..."), nil
	case gosecReleaseAIX:
		return append(args, "./internal/tools/release/..."), nil
	case gosecProvider:
		args = append(args, "-terse", "-track-suppressions", "-nosec-require-rules", "-nosec-require-justification")
		for _, dir := range packages {
			rel, err := filepath.Rel(a.root, dir)
			if err != nil || !filepath.IsAbs(dir) || !filepath.IsLocal(rel) {
				return nil, fmt.Errorf("invalid provider package directory %q", dir)
			}
			args = append(args, "."+string(filepath.Separator)+rel)
		}
		return args, nil
	default:
		return nil, errors.New("invalid native scan scope")
	}
}

func decodeGosecReport(raw []byte, exitCode int) ([]gosecFinding, error) {
	var report struct {
		Errors map[string]json.RawMessage `json:"Golang errors"`
		Issues []gosecFinding
		Stats  struct{ Files int }
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		return nil, fmt.Errorf("decode native report: %w", err)
	}
	if len(report.Errors) != 0 || report.Stats.Files < 1 {
		return nil, fmt.Errorf("native report is incomplete (%d files, %d error groups)", report.Stats.Files, len(report.Errors))
	}
	var unsuppressed int
	for _, finding := range report.Issues {
		if len(finding.Suppressions) == 0 {
			unsuppressed++
		}
	}
	if (exitCode == 1) != (unsuppressed != 0) {
		return nil, fmt.Errorf("native exit %d disagrees with the %d unsuppressed findings", exitCode, unsuppressed)
	}
	return report.Issues, nil
}

func (a auditSystem) providerGosec(args []string) (int, error) {
	if len(args) != 0 {
		return 2, errors.New("provider-gosec takes no arguments")
	}
	var listing bytes.Buffer
	list := a
	list.stdout = &listing
	// Scan the repository packages built by the provider's main package.
	cmd := exec.Command("go", "list", "-deps", "-f", "{{if .Module}}{{if .Module.Main}}{{.Dir}}{{end}}{{end}}", ".")
	if code, err := list.command(cmd); err != nil || code != 0 {
		return 2, fmt.Errorf("list provider packages: exit %d: %v", code, err)
	}
	var packages []string
	for dir := range strings.SplitSeq(listing.String(), "\n") {
		if dir != "" {
			packages = append(packages, dir)
		}
	}
	if !slices.Contains(packages, a.root) {
		return 2, errors.New("package list is missing the provider's main package")
	}
	binary, err := a.install(gosecAudit)
	if err != nil {
		return 2, err
	}
	findings, err := a.scanGosecPackages(binary, gosecProvider, packages)
	if err != nil {
		return 2, err
	}
	return a.checkProviderGosec(findings)
}

func (a auditSystem) checkProviderGosec(findings []gosecFinding) (int, error) {
	var unsuppressed, invalid int
	var lines []string
	for _, finding := range findings {
		key, err := finding.key(a.root)
		if err != nil {
			return 2, err
		}
		site := fmt.Sprintf("%s:%s: %s", key.file, finding.Line, finding.Rule)
		if len(finding.Suppressions) == 0 {
			unsuppressed++
			lines = append(lines, fmt.Sprintf("%s %s", site, finding.Details))
		}
		for _, suppression := range finding.Suppressions {
			if suppression.Kind != "inSource" || strings.TrimSpace(suppression.Justification) == "" {
				invalid++
				lines = append(lines, fmt.Sprintf("%s invalid suppression (%s): %q", site, suppression.Kind, suppression.Justification))
				continue
			}
			lines = append(lines, fmt.Sprintf("%s suppressed -- %s", site, suppression.Justification))
		}
	}
	slices.Sort(lines)
	for _, line := range lines {
		fmt.Fprintln(a.stdout, line)
	}
	fmt.Fprintf(a.stdout, "Provider gosec findings: %d unsuppressed, %d suppressed.\n", unsuppressed, len(findings)-unsuppressed)
	if unsuppressed+invalid != 0 {
		return 1, fmt.Errorf("%d unsuppressed findings, %d invalid suppressions", unsuppressed, invalid)
	}
	return 0, nil
}

func groupGosec(root string, findings []gosecFinding) (map[gosecFindingKey][]gosecFinding, error) {
	groups := make(map[gosecFindingKey][]gosecFinding, len(findings))
	for _, finding := range findings {
		key, err := finding.key(root)
		if err != nil {
			return nil, err
		}
		groups[key] = append(groups[key], finding)
	}
	return groups, nil
}

func (a auditSystem) compareGosec(before, after map[gosecFindingKey][]gosecFinding) (int, error) {
	var added []string
	for key, findings := range after {
		for _, finding := range findings[min(len(before[key]), len(findings)):] {
			added = append(added, fmt.Sprintf("%s:%s: %s %s", key.file, finding.Line, key.rule, key.details))
		}
	}
	slices.Sort(added)
	for _, finding := range added {
		fmt.Fprintln(a.stdout, finding)
	}
	if len(added) != 0 {
		return 1, errors.New("new native gosec findings")
	}
	return 0, nil
}

func (f gosecFinding) key(root string) (gosecFindingKey, error) {
	file, err := filepath.Rel(root, f.File)
	if err != nil || !filepath.IsLocal(file) || f.Rule == "" {
		return gosecFindingKey{}, errors.New("native report has an invalid file or rule")
	}
	first, last, hasEnd := strings.Cut(f.Line, "-")
	if !hasEnd {
		last = first
	}
	begin, beginErr := strconv.Atoi(first)
	end, endErr := strconv.Atoi(last)
	if beginErr != nil || endErr != nil || begin < 1 || end < begin {
		return gosecFindingKey{}, fmt.Errorf("%s: invalid gosec source span", file)
	}
	var statement []string
	for line := range strings.SplitSeq(f.Code, "\n") {
		prefix, text, _ := strings.Cut(line, ":")
		number, err := strconv.Atoi(prefix)
		if err == nil && number >= begin && number <= end {
			statement = append(statement, strings.TrimSpace(text))
		}
	}
	if len(statement) != end-begin+1 {
		return gosecFindingKey{}, fmt.Errorf("%s:%s: incomplete gosec source span", file, f.Line)
	}
	return gosecFindingKey{filepath.ToSlash(file), f.Rule, f.Severity, f.Confidence, f.Details, strings.Join(statement, "\n")}, nil
}

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

type gosecFinding struct {
	Rule       string `json:"rule_id"`
	File       string
	Line       string
	Code       string
	Severity   string
	Confidence string
	Details    string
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
	return a.gosecWithBinary(binary, base)
}

func (a auditSystem) gosecWithBinary(binary string, base auditSystem) (int, error) {
	before := make(map[gosecFindingKey][]gosecFinding)
	if err := base.observeGosec(binary, gosecObservations, before); err != nil {
		return 2, fmt.Errorf("base scan: %w", err)
	}
	after := make(map[gosecFindingKey][]gosecFinding)
	if err := a.observeGosec(binary, gosecObservations, after); err != nil {
		return 2, fmt.Errorf("current scan: %w", err)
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

func (a auditSystem) observeGosec(binary string, scans int, observed map[gosecFindingKey][]gosecFinding) error {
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

func (a auditSystem) scanGosec(binary string) ([]gosecFinding, error) {
	var raw bytes.Buffer
	a.stdout = &raw
	code, err := a.runAudit(binary, "-concurrency=1", "-fmt=json", "./...")
	if err != nil || (code != 0 && code != 1) {
		return nil, fmt.Errorf("native scanner exited %d: %v", code, err)
	}
	return decodeGosecReport(raw.Bytes(), code)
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
	if (exitCode == 1) != (len(report.Issues) != 0) {
		return nil, fmt.Errorf("native exit %d disagrees with the %d reported findings", exitCode, len(report.Issues))
	}
	return report.Issues, nil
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
	var baseCount, headCount int
	for _, findings := range before {
		baseCount += len(findings)
	}
	var added []string
	for key, findings := range after {
		headCount += len(findings)
		for _, finding := range findings[min(len(before[key]), len(findings)):] {
			added = append(added, fmt.Sprintf("%s:%s: %s %s", key.file, finding.Line, key.rule, key.details))
		}
	}
	slices.Sort(added)
	for _, finding := range added {
		fmt.Fprintln(a.stdout, finding)
	}
	fmt.Fprintf(a.stdout, "Native gosec findings: %d on base, %d on current, %d new.\n", baseCount, headCount, len(added))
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

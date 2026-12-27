package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

func (a auditSystem) providerLint(args []string) (int, error) {
	if len(args) != 2 {
		return 2, errors.New("provider-lint needs a scanner executable and base directory")
	}
	base := a
	base.root = filepath.Clean(args[1])
	previous, err := base.scanProviderLint(args[:1])
	if err != nil {
		return 2, fmt.Errorf("base: %w", err)
	}
	current, err := a.scanProviderLint(args[:1])
	if err != nil {
		return 2, err
	}
	return a.checkProviderFindings(current, previous)
}

type providerFinding struct {
	Position string `json:"posn"`
	Message  string `json:"message"`
}

type providerFindingKey struct {
	dir, rule, message string
}

func (a auditSystem) scanProviderLint(args []string) (map[providerFindingKey][]string, error) {
	command, err := a.goLinter(args, "tfproviderlint")
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	command.Stderr = &stderr
	raw, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("run tfproviderlint: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	if stderr.Len() != 0 {
		return nil, fmt.Errorf("load tfproviderlint packages: %s", strings.TrimSpace(stderr.String()))
	}
	return providerFindingGroups(raw, a.root)
}

func providerFindingGroups(raw []byte, root string) (map[providerFindingKey][]string, error) {
	var packages map[string]map[string][]providerFinding
	if err := json.Unmarshal(raw, &packages); err != nil {
		return nil, fmt.Errorf("read tfproviderlint report: %w", err)
	}
	if packages == nil {
		return nil, errors.New("tfproviderlint returned an empty report")
	}
	groups := make(map[providerFindingKey][]string)
	for _, rules := range packages {
		for rule, findings := range rules {
			if err := addProviderFindings(groups, root, rule, findings); err != nil {
				return nil, err
			}
		}
	}
	return groups, nil
}

func addProviderFindings(groups map[providerFindingKey][]string, root, rule string, findings []providerFinding) error {
	prefix := filepath.ToSlash(root) + "/"
	for _, finding := range findings {
		position := strings.TrimPrefix(filepath.ToSlash(finding.Position), prefix)
		file, _, ok := strings.Cut(position, ":")
		if !ok || !fs.ValidPath(file) || !strings.HasSuffix(file, ".go") {
			return fmt.Errorf("invalid tfproviderlint position %q", finding.Position)
		}
		key := providerFindingKey{path.Dir(file), rule, finding.Message}
		if !slices.Contains(groups[key], position) {
			groups[key] = append(groups[key], position)
		}
	}
	return nil
}

func (a auditSystem) checkProviderFindings(current, previous map[providerFindingKey][]string) (int, error) {
	var failures []string
	for key, positions := range current {
		slices.Sort(positions)
		for _, position := range positions[min(len(previous[key]), len(positions)):] {
			failures = append(failures, position+": "+key.message)
		}
	}
	slices.Sort(failures)
	for _, failure := range failures {
		fmt.Fprintln(a.stdout, failure)
	}
	if len(failures) != 0 {
		return 1, errors.New("review the new tfproviderlint findings")
	}
	return 0, nil
}

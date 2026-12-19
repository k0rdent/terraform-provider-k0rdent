package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

func attribute(dir string, owners map[string]string, files []string) (map[string]int, error) {
	totals := make(map[string]int)
	for _, file := range files {
		name := file
		if filepath.IsAbs(file) {
			rel, err := filepath.Rel(dir, file)
			if err != nil {
				return nil, err
			}
			name = rel
		}
		name = filepath.ToSlash(filepath.Clean(name))
		bucket, ok := owners[name]
		if !ok {
			return nil, fmt.Errorf("finding has no tracked owner: %q", file)
		}
		totals[bucket]++
	}
	return totals, nil
}

func gosecFindings(raw []byte) ([]string, error) {
	var report struct {
		Errors map[string][]struct {
			Err string `json:"error"`
		} `json:"Golang errors"`
		Issues []struct{ File string }
		Stats  struct{ Files int }
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		return nil, err
	}
	if len(report.Errors) != 0 {
		file := slices.Sorted(maps.Keys(report.Errors))[0]
		if entries := report.Errors[file]; len(entries) != 0 {
			return nil, fmt.Errorf("gosec could not analyze %s: %s", file, entries[0].Err)
		}
		return nil, fmt.Errorf("incomplete gosec report for %s", file)
	}
	if report.Stats.Files < 1 {
		return nil, errors.New("gosec did not analyze any files")
	}
	var paths []string
	for _, issue := range report.Issues {
		paths = append(paths, issue.File)
	}
	return paths, nil
}

func staticcheckFindings(raw []byte) ([]string, error) {
	return decodeStream(raw, func(issue struct {
		Code, Message string
		Location      struct{ File string }
	}) (string, error) {
		if issue.Code == "compile" || issue.Code == "" {
			return "", fmt.Errorf("staticcheck could not analyze source: %s", issue.Message)
		}
		if issue.Location.File == "" {
			return "", fmt.Errorf("staticcheck reported an issue without a file: %s", issue.Message)
		}
		return issue.Location.File, nil
	})
}

func lintFindings(raw []byte) ([]string, error) {
	var report struct {
		Issues []struct {
			FromLinter, Text string
			Pos              struct{ Filename string }
		}
		Report *struct {
			Error string
		}
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		return nil, err
	}
	if report.Report == nil {
		return nil, errors.New("golangci-lint JSON is missing its report")
	}
	if report.Report.Error != "" {
		return nil, errors.New(report.Report.Error)
	}
	var paths []string
	for _, issue := range report.Issues {
		if issue.FromLinter == "typecheck" {
			return nil, fmt.Errorf("golangci-lint could not analyze source: %s", issue.Text)
		}
		paths = append(paths, issue.Pos.Filename)
	}
	return paths, nil
}

func decodeStream[T any](raw []byte, value func(T) (string, error)) ([]string, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	var values []string
	for {
		var message T
		switch err := decoder.Decode(&message); err {
		case io.EOF:
			return values, nil
		case nil:
		default:
			return nil, err
		}
		result, err := value(message)
		if err != nil {
			return nil, err
		}
		if result != "" {
			values = append(values, result)
		}
	}
}

func sonarFindings(name string) ([]string, string, error) {
	if name == "" {
		return nil, "", errors.New("no SONAR_RESULT")
	}
	raw, err := readFile(name)
	if err != nil {
		return nil, "", err
	}
	var receipt struct {
		Status  string `json:"ce_status"`
		Scanner string `json:"scanner_image"`
		Issues  *[]struct{ Component string }
	}
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return nil, "", err
	}
	if receipt.Status != "SUCCESS" {
		return nil, "", errors.New("SONAR_RESULT must report ce_status SUCCESS")
	}
	if receipt.Issues == nil || receipt.Scanner == "" {
		return nil, "", errors.New("SONAR_RESULT has no issue paths or scanner identity")
	}
	var paths []string
	for _, issue := range *receipt.Issues {
		_, name, ok := strings.Cut(issue.Component, ":")
		if !ok || name == "" {
			return nil, receipt.Scanner, fmt.Errorf("invalid SonarQube file component %q", issue.Component)
		}
		paths = append(paths, name)
	}
	return paths, receipt.Scanner, nil
}

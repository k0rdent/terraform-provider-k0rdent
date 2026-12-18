package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
)

const sonarCap = "ci/sonar-quality.json"

type sonarValues struct {
	Lines       *int64       `json:"code_lines"`
	Functions   *int64       `json:"functions_over_15"`
	Above       *int64       `json:"points_above_15"`
	Smells      *int64       `json:"main_smells"`
	Duplication *json.Number `json:"duplicated_lines_percent"`
	Total       *int64       `json:"cognitive_points"`
}

func sonarRatchets(tree fs.FS, receiptPath string) ([]ratchetRow, error) {
	var baseline struct {
		Duplication *json.Number `json:"duplicated_lines_percent"`
	}
	capErr := readJSONFile(tree, sonarCap, &baseline)
	current, evidence, receiptErr := readSonarMeasurement(receiptPath)
	const informational = "Informational"
	rows := []ratchetRow{
		{"Sonar Go code lines", sonarCell(rawCount(current.Lines)), informational, evidence},
		{"Sonar S3776 functions over 15 per 1,000 lines", sonarCell(perThousand(current.Functions, current.Lines)), informational, evidence},
		{"Sonar S3776 points above 15 per 1,000 lines", sonarCell(perThousand(current.Above, current.Lines)), informational, evidence},
		{"Sonar non-test smells", sonarCell(rawCount(current.Smells)), informational, evidence},
		{"Sonar non-test smells per 1,000 lines", sonarCell(perThousand(current.Smells, current.Lines)), informational, evidence},
		{"Sonar duplicated lines percent", sonarCell(percentValue(current.Duplication)), presentLimit(percentValue(baseline.Duplication), "`"+sonarCap+"`"), evidence},
		{"Sonar total cognitive points", sonarCell(rawCount(current.Total)), informational, evidence},
		{"Sonar total cognitive points per 1,000 lines", sonarCell(perThousand(current.Total, current.Lines)), informational, evidence},
	}
	return rows, errors.Join(capErr, receiptErr)
}

func readJSONFile(tree fs.FS, name string, target any) error {
	raw, err := fs.ReadFile(tree, name)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func readSonarMeasurement(name string) (sonarValues, string, error) {
	if name == "" {
		return sonarValues{}, "Awaiting `SONAR_RESULT` from the SonarQube gate", nil
	}
	var receipt struct {
		Status string `json:"ce_status"`
		sonarValues
	}
	if err := readJSONFile(os.DirFS(filepath.Dir(name)), filepath.Base(name), &receipt); err != nil {
		return sonarValues{}, "Invalid `SONAR_RESULT`", fmt.Errorf("read SONAR_RESULT: %w", err)
	}
	if receipt.Status != "SUCCESS" {
		return sonarValues{}, "Incomplete `SONAR_RESULT`", errors.New("SONAR_RESULT must report ce_status SUCCESS")
	}
	if err := receipt.validate(); err != nil {
		return sonarValues{}, "Invalid `SONAR_RESULT`", err
	}
	return receipt.sonarValues, "Completed `SONAR_RESULT` receipt from the separate SonarQube gate", nil
}

func (v sonarValues) validate() error {
	for _, count := range []*int64{v.Lines, v.Functions, v.Above, v.Smells, v.Total} {
		if count == nil || *count < 0 {
			return errors.New("SONAR_RESULT must supply all five nonnegative SonarQube counts")
		}
	}
	if *v.Lines == 0 || v.Duplication == nil {
		return errors.New("SONAR_RESULT requires positive code_lines and duplicated_lines_percent")
	}
	if percent, err := v.Duplication.Float64(); err != nil || percent < 0 || percent > 100 {
		return errors.New("SONAR_RESULT requires duplicated_lines_percent within 0 to 100")
	}
	return nil
}

func rawCount(value *int64) string {
	if value == nil {
		return ""
	}
	return strconv.FormatInt(*value, 10)
}

func perThousand(count, lines *int64) string {
	if count == nil || lines == nil || *lines <= 0 {
		return ""
	}
	return fmt.Sprintf("%.6f (%d over %d lines)", 1000*float64(*count)/float64(*lines), *count, *lines)
}

func percentValue(value *json.Number) string {
	if value == nil {
		return ""
	}
	return value.String() + "%"
}

func sonarCell(value string) string {
	if value == "" {
		return notMeasured
	}
	return value
}

func presentLimit(value, reference string) string {
	if value == "" {
		return "No cap in " + reference
	}
	return value
}

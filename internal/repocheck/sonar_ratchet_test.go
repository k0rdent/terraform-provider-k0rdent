package repocheck

import (
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type sonarQuality struct {
	Lines             int64  `json:"code_lines"`
	Complexity        int64  `json:"cognitive_points"`
	MainSmells        int64  `json:"main_smells"`
	FunctionsOver15   int64  `json:"functions_over_15"`
	PointsAbove15     int64  `json:"points_above_15"`
	DuplicatedPercent string `json:"duplicated_lines_percent"`
}

func (q sonarQuality) validate() error {
	duplication, validPercent := new(big.Rat).SetString(q.DuplicatedPercent)
	if q.Lines <= 0 || q.Complexity < 0 || q.MainSmells < 0 || q.FunctionsOver15 < 0 ||
		q.FunctionsOver15 > q.MainSmells || q.PointsAbove15 < q.FunctionsOver15 ||
		q.PointsAbove15 > q.Complexity || q.FunctionsOver15 > (q.Complexity-q.PointsAbove15)/15 ||
		!validPercent || duplication.Sign() < 0 || duplication.Cmp(big.NewRat(100, 1)) > 0 {
		return fmt.Errorf("invalid SonarQube measurements: %+v", q)
	}
	return nil
}

func readSonarQuality(raw []byte, receipt bool) (sonarQuality, error) {
	var value sonarQuality
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return value, err
	}
	for _, key := range []string{"code_lines", "cognitive_points", "main_smells", "functions_over_15", "points_above_15", "duplicated_lines_percent"} {
		if body, ok := fields[key]; !ok || string(body) == "null" {
			return value, fmt.Errorf("SonarQube measurement is missing %s", key)
		}
	}
	if receipt && string(fields["ce_status"]) != `"SUCCESS"` {
		return value, fmt.Errorf("SonarQube did not complete successfully: %s", fields["ce_status"])
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		return value, err
	}
	return value, value.validate()
}

func sonarDuplicationRegression(got sonarQuality, limit string) string {
	current, _ := new(big.Rat).SetString(got.DuplicatedPercent)
	maximum, _ := new(big.Rat).SetString(limit)
	if current.Cmp(maximum) > 0 {
		return fmt.Sprintf("duplicated lines grew from %s%% to %s%%", limit, got.DuplicatedPercent)
	}
	return ""
}

func readSonarDuplicationLimit(t *testing.T, root string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "ci", "sonar-quality.json"))
	if err != nil {
		t.Fatal(err)
	}
	var limit struct {
		DuplicatedPercent string `json:"duplicated_lines_percent"`
	}
	if err := json.Unmarshal(data, &limit); err != nil {
		t.Fatal(err)
	}
	value, ok := new(big.Rat).SetString(limit.DuplicatedPercent)
	if !ok || value.Sign() < 0 || value.Cmp(big.NewRat(100, 1)) > 0 {
		t.Fatalf("invalid SonarQube duplication limit %q", limit.DuplicatedPercent)
	}
	return limit.DuplicatedPercent
}

func sonarSummary(got sonarQuality, duplicationLimit string) string {
	var out strings.Builder
	fmt.Fprintln(&out, "## SonarQube measurements")
	fmt.Fprintln(&out, "\n| Go source metric | Current | Limit |\n| --- | ---: | ---: |")
	for _, metric := range []struct {
		name  string
		value int64
	}{
		{"Functions over 15 cognitive points", got.FunctionsOver15},
		{"Cognitive points above 15", got.PointsAbove15},
		{"Non-test code smells", got.MainSmells},
		{"Total cognitive points", got.Complexity},
	} {
		rate := new(big.Rat).SetFrac64(metric.value, got.Lines)
		rate.Mul(rate, big.NewRat(1000, 1))
		fmt.Fprintf(&out, "| %s | %d | Informational |\n| %s per 1,000 lines | %s | Informational |\n",
			metric.name, metric.value, metric.name, rate.FloatString(6))
	}
	fmt.Fprintf(&out, "| Duplicated lines | %s%% | %s%% |\n", got.DuplicatedPercent, duplicationLimit)
	return out.String()
}

func checkSonarQuality(t *testing.T, got sonarQuality, duplicationLimit string) {
	t.Helper()
	summary := sonarSummary(got, duplicationLimit)
	t.Logf("\n%s", summary)
	if file := os.Getenv("GITHUB_STEP_SUMMARY"); file != "" {
		out, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, writeErr := out.WriteString(summary)
		closeErr := out.Close()
		if writeErr != nil || closeErr != nil {
			t.Fatalf("write SonarQube summary: %v; close: %v", writeErr, closeErr)
		}
	}
	if problem := sonarDuplicationRegression(got, duplicationLimit); problem != "" {
		t.Error(problem)
	}
}

// SONAR_RESULT allows comparing an existing receipt from the same scanner.
func TestSonarQualityHasNotRegressed(t *testing.T) {
	path := os.Getenv("SONAR_RESULT")
	if path == "" {
		t.Skip("set SONAR_RESULT to a completed scan receipt")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := readSonarQuality(raw, true)
	if err != nil {
		t.Fatal(err)
	}
	checkSonarQuality(t, got, readSonarDuplicationLimit(t, repoRoot(t)))
}

func TestSonarQualityOnlyLimitsDuplication(t *testing.T) {
	quality := sonarQuality{Lines: 200, Complexity: 120, MainSmells: 4, FunctionsOver15: 3, PointsAbove15: 9, DuplicatedPercent: "0.10"}
	if problem := sonarDuplicationRegression(quality, "0.1"); problem != "" {
		t.Error(problem)
	}
	if summary := sonarSummary(quality, "0.1"); strings.Count(summary, "Informational") != 8 {
		t.Fatalf("expected four informational counts and their rates:\n%s", summary)
	}
	quality.DuplicatedPercent = "0.11"
	if problem := sonarDuplicationRegression(quality, "0.1"); problem != "duplicated lines grew from 0.1% to 0.11%" {
		t.Errorf("unexpected duplication result %q", problem)
	}
}

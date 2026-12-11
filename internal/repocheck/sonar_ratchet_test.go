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

type sonarAxis struct {
	name           string
	value, ceiling int64
}

func sonarCountAxes(got, baseline sonarQuality) []sonarAxis {
	return []sonarAxis{
		{"functions over 15 cognitive points", got.FunctionsOver15, baseline.FunctionsOver15},
		{"cognitive points above 15", got.PointsAbove15, baseline.PointsAbove15},
		{"non-test code smells", got.MainSmells, baseline.MainSmells},
	}
}

func sonarRegressions(got, baseline sonarQuality) []string {
	var failures []string
	for _, axis := range sonarCountAxes(got, baseline) {
		if axis.value > axis.ceiling {
			failures = append(failures, fmt.Sprintf("%s count grew from %d to %d", axis.name, axis.ceiling, axis.value))
		}
		current := new(big.Rat).SetFrac64(axis.value, got.Lines)
		limit := new(big.Rat).SetFrac64(axis.ceiling, baseline.Lines)
		if current.Cmp(limit) > 0 {
			failures = append(failures, fmt.Sprintf("%s per Go line grew from %s to %s", axis.name, limit.FloatString(9), current.FloatString(9)))
		}
	}
	current, _ := new(big.Rat).SetString(got.DuplicatedPercent)
	limit, _ := new(big.Rat).SetString(baseline.DuplicatedPercent)
	if current.Cmp(limit) > 0 {
		failures = append(failures, fmt.Sprintf("duplicated lines grew from %s%% to %s%%", baseline.DuplicatedPercent, got.DuplicatedPercent))
	}
	return failures
}

func readSonarBaseline(t *testing.T, root string) sonarQuality {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "ci", "sonar-quality.json"))
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := readSonarQuality(data, false)
	if err != nil {
		t.Fatal(err)
	}
	return baseline
}

func sonarSummary(got, baseline sonarQuality) string {
	var out strings.Builder
	fmt.Fprintln(&out, "## SonarQube ratchets")
	fmt.Fprintln(&out, "\n| Go source metric | Current | Limit |\n| --- | ---: | ---: |")
	perThousand := func(value, lines int64) string {
		return new(big.Rat).Mul(big.NewRat(value, lines), big.NewRat(1000, 1)).FloatString(6)
	}
	for _, axis := range sonarCountAxes(got, baseline) {
		fmt.Fprintf(&out, "| %s, count | %d | %d |\n| %s per 1,000 lines | %s | %s |\n",
			axis.name, axis.value, axis.ceiling, axis.name, perThousand(axis.value, got.Lines), perThousand(axis.ceiling, baseline.Lines))
	}
	fmt.Fprintf(&out, "| Duplicated lines | %s%% | %s%% |\n", got.DuplicatedPercent, baseline.DuplicatedPercent)
	fmt.Fprintf(&out, "| Total cognitive points per 1,000 lines | %s | Informational |\n", perThousand(got.Complexity, got.Lines))
	return out.String()
}

func checkSonarQuality(t *testing.T, got, baseline sonarQuality) {
	t.Helper()
	summary := sonarSummary(got, baseline)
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
	for _, problem := range sonarRegressions(got, baseline) {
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
	checkSonarQuality(t, got, readSonarBaseline(t, repoRoot(t)))
}

func TestSonarQualityRejectsGrowthHiddenByLines(t *testing.T) {
	base := sonarQuality{Lines: 100, Complexity: 100, MainSmells: 3, FunctionsOver15: 2, PointsAbove15: 6, DuplicatedPercent: "0.1"}
	for _, test := range []struct {
		name string
		edit func(*sonarQuality)
		want []string
	}{
		{"same", func(*sonarQuality) {}, nil},
		{"total points are informational", func(q *sonarQuality) { q.Complexity *= 2 }, nil},
		{"second over-limit function hidden in more lines", func(q *sonarQuality) { q.FunctionsOver15++; q.Lines *= 2 }, []string{"functions over 15 cognitive points count"}},
		{"more excess in the same functions", func(q *sonarQuality) { q.PointsAbove15++ }, []string{"cognitive points above 15 count", "cognitive points above 15 per Go line"}},
		{"new unrelated smell", func(q *sonarQuality) { q.MainSmells++ }, []string{"non-test code smells count", "non-test code smells per Go line"}},
		{"same counts in fewer lines", func(q *sonarQuality) { q.Lines-- }, []string{"functions over 15 cognitive points per Go line", "cognitive points above 15 per Go line", "non-test code smells per Go line"}},
		{"duplicate line density", func(q *sonarQuality) { q.DuplicatedPercent = "0.2" }, []string{"duplicated lines grew"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := base
			test.edit(&got)
			failures := sonarRegressions(got, base)
			if len(failures) != len(test.want) {
				t.Fatalf("regressions = %q, want %q", failures, test.want)
			}
			for i, want := range test.want {
				if !strings.Contains(failures[i], want) {
					t.Errorf("regression %q, want %q", failures[i], want)
				}
			}
		})
	}
}

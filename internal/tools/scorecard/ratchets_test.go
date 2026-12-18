package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

func TestSonarScorecardDisplaysMeasurementsAndDuplicationLimit(t *testing.T) {
	t.Parallel()
	tree := fstest.MapFS{
		sonarCap: {Data: []byte(`{"duplicated_lines_percent":"0.1"}`)},
	}
	rows, err := sonarRatchets(tree, "")
	if err != nil || !slices.ContainsFunc(rows, func(row ratchetRow) bool {
		return row.measure == "Sonar duplicated lines percent" && row.current == notMeasured && row.limit == "0.1%"
	}) {
		t.Fatalf("missing receipt yielded %v, %v", rows, err)
	}

	receipt := filepath.Join(t.TempDir(), "scan.json")
	if writeErr := os.WriteFile(receipt, []byte(`{"ce_status":"SUCCESS","code_lines":1000,"functions_over_15":2,"points_above_15":8,"main_smells":1,"duplicated_lines_percent":"1.30","cognitive_points":210}`), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	rows, err = sonarRatchets(tree, receipt)
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct{ measure, current, limit string }{
		{"Sonar Go code lines", "1000", "Informational"},
		{"Sonar S3776 functions over 15 per 1,000 lines", "2.000000 (2 over 1000 lines)", "Informational"},
		{"Sonar S3776 points above 15 per 1,000 lines", "8.000000 (8 over 1000 lines)", "Informational"},
		{"Sonar non-test smells", "1", "Informational"},
		{"Sonar non-test smells per 1,000 lines", "1.000000 (1 over 1000 lines)", "Informational"},
		{"Sonar duplicated lines percent", "1.30%", "0.1%"},
		{"Sonar total cognitive points", "210", "Informational"},
		{"Sonar total cognitive points per 1,000 lines", "210.000000 (210 over 1000 lines)", "Informational"},
	} {
		i := slices.IndexFunc(rows, func(row ratchetRow) bool { return row.measure == check.measure })
		if i < 0 || rows[i].current != check.current || rows[i].limit != check.limit {
			t.Errorf("%s yielded %v", check.measure, rows)
		}
	}
}

func TestIncompleteSonarReceiptCannotSupplyCurrentValues(t *testing.T) {
	t.Parallel()
	for _, jsonText := range []string{
		`{"ce_status":"PENDING","code_lines":1000}`,
		`{"ce_status":"SUCCESS","code_lines":1000,"functions_over_15":0,"points_above_15":0,"main_smells":0,"cognitive_points":0}`,
		`{"ce_status":"SUCCESS","code_lines":1000,"functions_over_15":0,"points_above_15":0,"main_smells":0,"cognitive_points":0,"duplicated_lines_percent":"101"}`,
	} {
		receipt := filepath.Join(t.TempDir(), "scan.json")
		if err := os.WriteFile(receipt, []byte(jsonText), 0o600); err != nil {
			t.Fatal(err)
		}
		current, _, err := readSonarMeasurement(receipt)
		if err == nil || current.Lines != nil {
			t.Errorf("invalid receipt reported current values: %s, %v, %v", jsonText, current, err)
		}
	}
}

func TestLightweightRatchetsUseExistingChecks(t *testing.T) {
	t.Parallel()
	tree := fstest.MapFS{
		apiRecord:                               {Data: []byte(`{"managed_resources":["a","b","c"],"steps":{"real-walkthrough/network-destroy inventory":"PASS"}}`)},
		apiRequired:                             {Data: []byte("a\nb\n")},
		"internal/tools/providerlines/check.go": {},
	}
	run := func(name string, args ...string) (string, error) {
		switch strings.Join(append([]string{name}, args...), " ") {
		case "go run ./internal/tools/commentratchet -density-baseline ci/comment-density.tsv":
			return "Go comments: 201 over 1010 code lines, 19.900990 per 100\n" +
				"Provider comment reference: 200 over 1000 code lines\n" +
				"warning: provider comment count exceeds its recorded reference (info only)\n", nil
		case "go run ./internal/tools/commentratchet -baseline ci/comment-lines.tsv":
			return "Provider per-file comments: 12 lines, recorded 9 across 2 files\n" +
				"warning: first.go has 7 comment lines, recorded 4 (info only)\n", nil
		case "go run ./internal/tools/commentratchet -sdk-baseline ci/comment-density.tsv":
			return "SDK non-doc comments: 30 lines, recorded 25\n" +
				"warning: SDK non-doc comment count exceeds its recorded reference (info only)\n", nil
		case "make --no-print-directory weighted-crud-check":
			return "Peer rank: 1 of 6\n| Weighted CRUD lines | 41.25 | 40 |\n| Weighted CRUD lines per resource | 12 | 13 |\n", errors.New("count exceeds ceiling")
		case "make --no-print-directory real-api-record-check":
			return "", errors.New("stale fake hash")
		default:
			t.Fatalf("unexpected checker %s %v", name, args)
			return "", nil
		}
	}
	comments := commentRatchets(run)
	weighted, weightedErr := weightedRatchets(tree, run)
	api, apiErr := realAPIRatchets(tree, run)
	if weightedErr == nil || apiErr == nil {
		t.Fatalf("checker failures were lost: %v %v", weightedErr, apiErr)
	}
	for i, want := range []struct{ current, recorded string }{
		{"19.900990 per 100 (201 comments)", "200 comments over 1000 code lines"},
		{"12 lines across 2 files", "9 recorded lines"},
		{"30 lines", "25 recorded lines"},
	} {
		if got := comments[i]; got.current != want.current || got.limit != want.recorded ||
			!strings.Contains(got.evidence, "info only") || !strings.Contains(got.evidence, "warning: over recorded reference") {
			t.Errorf("comment row %d yielded %v, want %v and an informational warning", i, got, want)
		}
	}
	if weighted[0].current != "41.25" || weighted[0].limit != "40" {
		t.Errorf("weighted CRUD current and limit: %v", weighted)
	}
	if api[0].current != unavailable || api[0].limit != "2 required types" || api[1].current != unavailable {
		t.Errorf("stale record presented as verified: %v", api)
	}
	var out bytes.Buffer
	printRatchets(&out, slices.Concat(comments, weighted, api))
	if bytes.Contains(out.Bytes(), []byte("Peer rank")) || !bytes.Contains(out.Bytes(), []byte("FAIL")) {
		t.Errorf("unexpected checker summary: %s", &out)
	}
}

func TestMissingWeightedGateIsReportedWithoutRunningIt(t *testing.T) {
	t.Parallel()
	rows, err := weightedRatchets(fstest.MapFS{}, func(string, ...string) (string, error) {
		t.Fatal("ran the weighted checker without its source")
		return "", nil
	})
	if err != nil || rows[0].current != notMeasured || rows[1].limit != unavailable {
		t.Fatalf("missing weighted gate yielded %v, %v", rows, err)
	}
}

func TestFailedRepositoryRatchetShowsTheMeasuredValue(t *testing.T) {
	t.Parallel()
	tree := fstest.MapFS{
		"internal/repocheck/script_lines_test.go": {Data: []byte("package repocheck\nconst maxBuildAndTestShellLines = 48\n")},
		"internal/repocheck/file_cycle_test.go":   {Data: []byte("package repocheck\nconst maxProviderFileCycle = 1\n")},
		"ci/cognitive-complexity.tsv":             {Data: []byte("code\t16\ntests\t74\n")},
	}
	tests := repoTests{
		passed: map[string]bool{fileCycleTest: true, cognitiveTest: true},
		output: map[string]string{buildScriptTest: "build and test shell has 49 nonblank, noncomment lines, ceiling 48"},
	}
	rows, err := localRatchets(tree, tests)
	if err == nil || rows[1].current != "49" || rows[1].limit != "48" || !strings.HasPrefix(rows[1].evidence, "FAIL") {
		t.Fatalf("failed shell check yielded %v, %v", rows, err)
	}
	if rows[2].current != "1" || rows[3].current != "16" || !strings.HasPrefix(rows[2].evidence, "PASS") {
		t.Fatalf("passing checks yielded %v", rows)
	}
}

func TestMalformedCommentReferenceDoesNotFailScorecard(t *testing.T) {
	t.Parallel()
	tree := fstest.MapFS{
		sonarCap:    {Data: []byte(`{}`)},
		planBudget:  {Data: []byte(`{}`)},
		apiRecord:   {Data: []byte(`{"managed_resources":["a"]}`)},
		apiRequired: {Data: []byte("a\n")},
		"internal/repocheck/script_lines_test.go": {Data: []byte("package repocheck\nconst maxBuildAndTestShellLines = 48\n")},
		"internal/repocheck/file_cycle_test.go":   {Data: []byte("package repocheck\nconst maxProviderFileCycle = 1\n")},
		"ci/cognitive-complexity.tsv":             {Data: []byte("code\t16\ntests\t74\n")},
	}
	tests := repoTests{passed: map[string]bool{buildScriptTest: true, fileCycleTest: true, cognitiveTest: true}}
	run := func(name string, args ...string) (string, error) {
		if name == "go" && slices.Contains(args, "./internal/tools/commentratchet") {
			return "comment-ratchet: malformed comment TSV", errors.New("exit status 1")
		}
		if name == "make" && slices.Contains(args, "real-api-record-check") {
			return "", nil
		}
		t.Fatalf("unexpected checker %s %v", name, args)
		return "", nil
	}
	rows, err := collectRatchets(tree, "", run, tests)
	if err != nil {
		t.Fatalf("comment reporting failed scorecard checks: %v", err)
	}
	for _, name := range []string{"Go comment density and total", "Go per-file comments", "SDK non-doc comments"} {
		idx := slices.IndexFunc(rows, func(row ratchetRow) bool { return row.measure == name })
		if idx < 0 || rows[idx].current != unavailable ||
			!strings.Contains(rows[idx].evidence, "info only") || !strings.Contains(rows[idx].evidence, "measurement unavailable") {
			t.Errorf("missing unavailable informational row for %s: %v", name, rows)
		}
	}
}

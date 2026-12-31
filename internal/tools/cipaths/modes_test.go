package main

import (
	"bytes"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func eventSelection(t *testing.T, event string, args ...string) map[string]json.RawMessage {
	t.Helper()
	var out bytes.Buffer
	if err := run(t.Context(), append([]string{"-repo", "../../..", "-event", event}, args...), &out); err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestEventMatrices(t *testing.T) {
	for _, event := range []string{"pull_request", "push main", "push release-v0.2.x", "schedule", "workflow_dispatch", "workflow_call", "release"} {
		t.Run(event, func(t *testing.T) {
			kind, _, _ := strings.Cut(event, " ")
			got := eventSelection(t, kind, "-path", ".github/workflows/ci.yml")
			var matrices map[string][]map[string]any
			if err := json.Unmarshal(got["matrices"], &matrices); err != nil {
				t.Fatalf("read selected matrices: %v", err)
			}
			want := map[string]struct {
				axis        string
				light, full []any
			}{
				"testacc":          {"terraform", []any{"1.17.3"}, []any{"1.16.7", "1.17.3", "1.15.5"}},
				"upgrade":          {"terraform", []any{"1.17.3"}, []any{"1.16.7", "1.17.3", "1.15.5"}},
				"cbd-recovery":     {"terraform", []any{"1.17.3"}, []any{"1.15.5", "1.17.3"}},
				"testacc-opentofu": {"tofu", []any{"1.13.13"}, []any{"1.12.15", "1.13.13"}},
				"formal":           {"seed", []any{float64(55)}, []any{float64(55), float64(7), float64(13)}},
				"plan-quality":     {"command", []any{"terraform", "tofu"}, []any{"terraform", "tofu"}},
			}
			for job, tc := range want {
				versions := tc.full
				if event == "pull_request" {
					versions = tc.light
				}
				var expected []map[string]any
				if job == "testacc" || job == "testacc-opentofu" {
					for shard := 1; shard <= 5; shard++ {
						for _, version := range versions {
							expected = append(expected, map[string]any{tc.axis: version, "shard": float64(shard)})
						}
					}
				} else {
					for _, version := range versions {
						expected = append(expected, map[string]any{tc.axis: version})
					}
				}
				if !reflect.DeepEqual(matrices[job], expected) {
					t.Errorf("%s matrix = %v, want %v", job, matrices[job], expected)
				}
			}
			var jobs map[string]bool
			if err := json.Unmarshal(got["jobs"], &jobs); err != nil {
				t.Fatal(err)
			}
			for job, selected := range jobs {
				if event != "pull_request" && !selected {
					t.Errorf("full mode omitted %s", job)
				}
			}
			if jobs["openssf-scorecard"] != (event != "pull_request") {
				t.Errorf("OpenSSF Scorecard selection = %t", jobs["openssf-scorecard"])
			}
		})
	}
}

func TestProviderAndDocsSelectionsOmitUnrelatedSuites(t *testing.T) {
	for _, tc := range []struct {
		path     string
		wantSDK  bool
		wantJobs string
	}{
		{path: "docs/guides/import.md", wantJobs: wholeTreeJobs + " docs test"},
		{path: "internal/provider/resource_project.go", wantJobs: wholeTreeJobs + " " + productJobs},
		{path: "internal/k0rdent/sdk/client.go", wantSDK: true, wantJobs: wholeTreeJobs + " " + productJobs + " test-sdk"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			got := eventSelection(t, "pull_request", "-path", tc.path)
			var selected selection
			if err := json.Unmarshal(got["jobs"], &selected.Jobs); err != nil {
				t.Fatal(err)
			}
			requireExactJobs(t, selected, tc.wantJobs)
			if err := json.Unmarshal(got["matrices"], &selected.Matrices); err != nil {
				t.Fatal(err)
			}
			if _, sdk := selected.Matrices["test-sdk"]; sdk != tc.wantSDK {
				t.Errorf("SDK unit matrix selected = %t, want %t", sdk, tc.wantSDK)
			}
		})
	}
}

func TestPRChecksHaveFullCounterparts(t *testing.T) {
	pr := eventSelection(t, "pull_request", "-path", ".github/workflows/ci.yml")
	full := eventSelection(t, "workflow_call")
	var prJobs, fullJobs map[string]bool
	var prMatrix, fullMatrix map[string][]map[string]any
	for _, input := range []struct {
		raw json.RawMessage
		dst any
	}{{pr["jobs"], &prJobs}, {full["jobs"], &fullJobs}, {pr["matrices"], &prMatrix}, {full["matrices"], &fullMatrix}} {
		if err := json.Unmarshal(input.raw, input.dst); err != nil {
			t.Fatal(err)
		}
	}
	for _, job := range slices.Sorted(maps.Keys(prJobs)) {
		if !prJobs[job] {
			continue
		}
		if !fullJobs[job] {
			t.Errorf("%s can run on a pull request but is absent from full CI", job)
		}
		for _, leg := range prMatrix[job] {
			if !slices.ContainsFunc(fullMatrix[job], func(fullLeg map[string]any) bool {
				return reflect.DeepEqual(leg, fullLeg)
			}) {
				t.Errorf("%s pull request leg %v has no full CI counterpart", job, leg)
			}
		}
	}
}

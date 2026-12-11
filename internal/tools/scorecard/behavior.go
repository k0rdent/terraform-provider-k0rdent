package main

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
)

const (
	apiRecord   = "ci/real-api/record.json"
	apiRequired = "ci/real-api/required-managed-resources"
	planBudget  = "ci/unknown-budget.json"
)

func realAPIRatchets(tree fs.FS, run runChecker) ([]ratchetRow, error) {
	var record struct {
		Managed []string          `json:"managed_resources"`
		Steps   map[string]string `json:"steps"`
	}
	recordErr := readJSONFile(tree, apiRecord, &record)
	required, capErr := fs.ReadFile(tree, apiRequired)
	_, err := run("make", "--no-print-directory", "real-api-record-check")
	evidence := checkerStatus(err, "make real-api-record-check (existing record)")
	managed, cleanup := unavailable, unavailable
	if recordErr == nil && err == nil {
		managed = fmt.Sprintf("%d recorded types", len(record.Managed))
		if value := record.Steps["real-walkthrough/network-destroy inventory"]; value != "" {
			cleanup = value + " in the verified record"
		}
	}
	limit := unavailable
	if capErr == nil {
		limit = fmt.Sprintf("%d required types", len(strings.Fields(string(required))))
	}
	return []ratchetRow{
		{"Real API managed-resource coverage", managed, limit, evidence},
		{"Clean destroy, network walkthrough inventory", cleanup, "PASS in the checked record", evidence},
	}, errors.Join(recordErr, capErr, checkerError(err, "real API record"))
}

func userExperienceRatchets(tree fs.FS) ([]ratchetRow, error) {
	rows := []ratchetRow{
		{"Walkthrough refresh-only re-plan", notMeasured, "No resource drift or output changes", "`make plan-quality`"},
		{"Invalid configuration rejected at plan", notMeasured, "Assertions in acceptance", "`make plan-fake` and `make testacc`"},
		{"Interrupted apply and destroy recovery", notMeasured, "Recovery assertions in acceptance", "`make testacc`"},
		{"Actionable refusal diagnostics", notMeasured, "Diagnostic assertions in acceptance", "`make testacc`"},
		{"Prior-release state upgrade", notMeasured, "Empty plan after loading prior state", "`make upgrade-test`"},
	}
	var budget struct {
		Scenarios map[string]struct {
			Resources map[string]struct{ Count int } `json:"resources"`
		} `json:"scenarios"`
	}
	err := readJSONFile(tree, planBudget, &budget)
	for _, name := range slices.Sorted(maps.Keys(budget.Scenarios)) {
		count := 0
		for _, resource := range budget.Scenarios[name].Resources {
			count += resource.Count
		}
		rows = append(rows, ratchetRow{
			"Unknown values, " + name, notMeasured, fmt.Sprintf("%d leaves with per-resource paths", count),
			"`make plan-quality` reads `" + planBudget + "`",
		})
	}
	return rows, err
}

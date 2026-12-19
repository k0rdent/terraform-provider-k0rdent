package main

import (
	"encoding/json"

	"path/filepath"
	"testing"
)

func TestPlantedFindingUsesTheFilesBucket(t *testing.T) {
	const file = "internal/fixture/deep/flagged.go"
	dir := checkoutFixture(t, map[string]string{file: "package fixture\n"})
	owners, err := ownership(dir, []byte("fake-api internal/**\n"))
	if err != nil {
		t.Fatal(err)
	}
	paths, err := gosecFindings([]byte(`{"Golang errors":{},"Stats":{"files":1},"Issues":[{"file":` +
		quoteJSON(t, filepath.Join(dir, file)) + `,"rule_id":"G101"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	totals, err := attribute(dir, owners, paths)
	if err != nil || totals["fake-api"] != 1 || len(totals) != 1 {
		t.Fatalf("attributed findings = %v, %v; want one in fake-api", totals, err)
	}
}

func quoteJSON(t *testing.T, value string) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestSonarReceiptAttributesIssuesFromTheirComponents(t *testing.T) {
	const receipt = `{"ce_status":"SUCCESS","scanner_image":"scanner@sha256:test","code_lines":11,
		"functions_over_15":1,"points_above_15":1,"cognitive_points":16,"main_smells":1,
		"duplicated_lines_percent":"0","issues":[{"Component":"project:pkg/service.go"}]}`
	dir := checkoutFixture(t, map[string]string{"receipt.json": receipt, "pkg/service.go": "package service\n"})
	paths, image, err := sonarFindings(filepath.Join(dir, "receipt.json"))
	if err != nil || image != "scanner@sha256:test" {
		t.Fatalf("read receipt = %q, %v", image, err)
	}
	totals, err := attribute(dir, map[string]string{"pkg/service.go": sdk}, paths)
	if err != nil || totals[sdk] != 1 || len(totals) != 1 {
		t.Fatalf("attributed SonarQube receipt = %v, %v; want one in sdk", totals, err)
	}
}

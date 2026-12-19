package main

import (
	"strings"
	"testing"
)

func TestRatchetAcceptsGuardThatChangesOnlyTheLegacyMajority(t *testing.T) {
	t.Parallel()
	const path = "internal/provider/resource_demo.go"
	const source = `package provider

const note = "counted by the old file majority"

func Create() {
	submit()
}

func ModifyPlan() {
}
`
	const validator = `
func ValidateMode() {
	if mode() != "active" {
		diags.AddWarning("invalid mode", "ignored")
	}
}
`
	before := classifyFixture(t, path, source)
	after := classifyFixture(t, path, strings.Replace(source, "func ModifyPlan() {", "func ModifyPlan() {\n\tValidateMode()", 1)+validator)
	if before.majority != crud || after.majority != guard || after.RawCRUD >= before.RawCRUD {
		t.Fatalf("fixture did not reproduce the old false refusal: %c/%d -> %c/%d", before.majority, before.RawCRUD, after.majority, after.RawCRUD)
	}
	base := sizeSnapshot{files: []sourceFile{before}}
	head := sizeSnapshot{files: []sourceFile{after}}
	if err := sizeFindings(head, &base, false); err != nil {
		t.Fatalf("adding a guard without editing counted code must pass: %v", err)
	}
}

func TestRatchetIgnoresSharedStructFieldNamesWhenAFileIsDeleted(t *testing.T) {
	t.Parallel()
	old := classifyFixture(t, "internal/provider/resource_example.go", "package provider\nfunc Create() {}\ntype example struct {\n\tid string\n}\n")
	next := classifyFixture(t, "internal/provider/other_schema.go", "package provider\ntype other struct {\n\tid string\n\tvalues map[string][]int\n}\n")
	base := sizeSnapshot{files: []sourceFile{old}}
	head := sizeSnapshot{files: []sourceFile{next}}
	if err := sizeFindings(head, &base, false); err != nil {
		t.Fatalf("a struct field is not a package-level declaration: %v", err)
	}
}

func classifyFixture(t *testing.T, name, source string) sourceFile {
	t.Helper()
	file, err := classifyFile(name, []byte(source))
	if err != nil {
		t.Fatal(err)
	}
	return file
}

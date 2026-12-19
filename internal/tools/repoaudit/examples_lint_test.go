package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestExampleLintAcceptsOnlyExactReviewedIdentities(t *testing.T) {
	t.Parallel()
	known := exampleFindingIdentity{"demo/main.tf", "terraform_required_version", "known"}
	for _, tc := range []struct {
		name     string
		baseline []exampleFindingIdentity
		current  []exampleFindingIdentity
		want     string
	}{
		{"current", []exampleFindingIdentity{known}, []exampleFindingIdentity{known}, ""},
		{"new message", []exampleFindingIdentity{known}, []exampleFindingIdentity{known, {"demo/main.tf", "terraform_required_version", "new"}}, "(1 new)"},
		{"renamed file", []exampleFindingIdentity{known}, []exampleFindingIdentity{{"demo/other.tf", "terraform_required_version", "known"}}, ""},
		{"other directory", []exampleFindingIdentity{known}, []exampleFindingIdentity{{"other/main.tf", "terraform_required_version", "known"}}, "(1 new)"},
		{"repeated identity", []exampleFindingIdentity{known}, []exampleFindingIdentity{known, known}, "(1 new)"},
		{"fixed finding", []exampleFindingIdentity{known}, []exampleFindingIdentity{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			a := auditSystem{stdout: &out}
			code, err := a.checkExampleFindings(tc.current, tc.baseline)
			if tc.want == "" {
				if code != 0 || err != nil {
					t.Fatalf("scan = %d, %v; output: %s", code, err, &out)
				}
				return
			}
			if code != 1 || err == nil || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("scan = %d, %v; output: %s", code, err, &out)
			}
		})
	}
}

func TestExampleLintRejectsIncompleteReport(t *testing.T) {
	t.Parallel()
	for _, raw := range [][]byte{[]byte(`{"issues":null,"errors":[]}`), []byte(`{"issues":[],"errors":[{}]}`)} {
		if _, err := exampleFindingIdentities(raw, ".", nil); err == nil {
			t.Fatal("accepted an incomplete scan")
		}
	}
}

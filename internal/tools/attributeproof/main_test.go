package main

import (
	"io"
	"strings"
	"testing"
)

func TestAttributeRecordDoesNotCountAnUntestedField(t *testing.T) {
	t.Parallel()
	exercised := field{"k0rdent_project", "id"}
	untested := field{"k0rdent_project", "scorecard_padding"}
	observed := map[field]bool{exercised: true}
	documented := map[field]bool{exercised: true, untested: true}

	if err := compareFields(io.Discard, documented, observed, observed); err != nil {
		t.Fatal(err)
	}
	if err := compareFields(io.Discard, documented, observed, documented); err == nil ||
		!strings.Contains(err.Error(), "observations differ") {
		t.Fatalf("claiming credit for the untested field gave %v", err)
	}
	if err := compareFields(io.Discard, observed, documented, documented); err == nil ||
		!strings.Contains(err.Error(), "lack a documented managed schema") {
		t.Fatalf("claiming credit for a missing schema field gave %v", err)
	}
}

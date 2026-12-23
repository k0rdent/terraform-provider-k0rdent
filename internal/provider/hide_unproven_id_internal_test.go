package provider

import (
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
)

func TestHideUnprovenIDKeepsAttributePath(t *testing.T) {
	const id = "unconfirmed-1234"
	at := path.Root("node_pool").AtMapKey("workers").AtName("size")
	var input diag.Diagnostics
	input.AddAttributeError(at, "Cannot confirm "+id, "Read "+id)
	input.AddAttributeWarning(at, "Could not read "+id, "Look for "+id)
	output := hideUnprovenID(input, id)
	if len(output) != len(input) {
		t.Fatalf("rewrote %d diagnostics into %d", len(input), len(output))
	}
	for i, got := range output {
		attr, ok := got.(diag.DiagnosticWithPath)
		if !ok || !attr.Path().Equal(at) {
			t.Errorf("diagnostic %d lost its attribute path: %v", i, got)
		}
		if got.Severity() != input[i].Severity() || strings.Contains(got.Summary()+got.Detail(), id) {
			t.Errorf("diagnostic %d has wrong severity or still shows ID: %v", i, got)
		}
	}
}

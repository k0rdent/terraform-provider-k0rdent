package provider

import (
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
)

func TestNetworkDescriptionExplainsNodePoolAttachment(t *testing.T) {
	t.Parallel()
	var resp resource.SchemaResponse
	(&networkResource{}).Schema(t.Context(), resource.SchemaRequest{}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(diagText(resp.Diagnostics))
	}
	got := resp.Schema.MarkdownDescription
	if !strings.Contains(got, "Node pools can't attach to networks created by this resource.") ||
		strings.Contains(got, "workloads attach to") {
		t.Errorf("network description needs to explain the node pool attachment limit:\n%s", got)
	}
}

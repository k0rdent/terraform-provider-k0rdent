package provider

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
)

func TestEffectiveSecurityGroupsDescribeDesiredBindings(t *testing.T) {
	var resp datasource.SchemaResponse
	(&effectiveSecurityGroupsDataSource{}).Schema(context.Background(), datasource.SchemaRequest{}, &resp)
	checkEffectiveSecurityGroupsSchema(t, resp)
	checkEffectiveSecurityGroupsExample(t)
	checkEffectiveSecurityGroupsRelatedPages(t)
}

func checkEffectiveSecurityGroupsSchema(t *testing.T, resp datasource.SchemaResponse) {
	text := resp.Schema.MarkdownDescription
	for _, want := range []string{"desired configuration", "direct VPC binding", "owner"} {
		if !strings.Contains(text, want) {
			t.Errorf("schema description does not name %q:\n%s", want, text)
		}
	}
	for _, wrong := range []string{"actually filter", "nothing filters interfaces", "always return empty", "An empty list for a VPC means"} {
		if strings.Contains(text, wrong) {
			t.Errorf("schema description overstates the result with %q:\n%s", wrong, text)
		}
	}
	if !strings.Contains(text, "For a `vpc` read, an empty list means no direct VPC binding") {
		t.Errorf("schema does not limit the direct-binding reading to VPC queries:\n%s", text)
	}
	vpcs, ok := resp.Schema.Attributes["vpcs"].(schema.ListNestedAttribute)
	if !ok {
		t.Fatal("vpcs is not a nested list attribute")
	}
	groups, ok := vpcs.NestedObject.Attributes["security_groups"].(schema.ListNestedAttribute)
	if !ok {
		t.Fatal("security_groups is not a nested list attribute")
	}
	if !strings.Contains(groups.MarkdownDescription, "desired groups") || strings.Contains(groups.MarkdownDescription, "reaching interfaces") {
		t.Errorf("nested group description does not describe the merged desired list: %s", groups.MarkdownDescription)
	}
}

func checkEffectiveSecurityGroupsExample(t *testing.T) {
	example, err := os.ReadFile("../../examples/data-sources/k0rdent_effective_security_groups/data-source.tf")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"merged desired groups", "For a vpc query, an empty list"} {
		if !strings.Contains(string(example), want) {
			t.Errorf("cluster example does not say %q:\n%s", want, example)
		}
	}
}

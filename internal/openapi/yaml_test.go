package openapi_test

import (
	"slices"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/openapi"
)

func TestPathItemKeepsDeclaredOperations(t *testing.T) {
	t.Parallel()

	var document yaml.Node
	if err := yaml.Unmarshal([]byte(`post: createNetwork
parameters: [project]
get: listNetworks
post: duplicate
trace: traceNetwork
`), &document); err != nil {
		t.Fatal(err)
	}
	item := document.Content[0]

	var operations []string
	for key, value := range openapi.Entries(item) {
		if openapi.IsMethod(openapi.Scalar(key)) {
			operations = append(operations, openapi.Scalar(value))
		}
	}
	if want := []string{"createNetwork", "listNetworks", "duplicate", "traceNetwork"}; !slices.Equal(operations, want) {
		t.Fatalf("operations = %q, want %q", operations, want)
	}
	if got := openapi.Scalar(openapi.Lookup(item, "post")); got != "createNetwork" {
		t.Errorf("first post = %q, want createNetwork", got)
	}
	if got := openapi.Lookup(item, "delete"); got != nil {
		t.Errorf("missing delete returned node %v", got)
	}
	if got := openapi.Scalar(openapi.Lookup(item, "parameters")); got != "" {
		t.Errorf("parameters sequence returned scalar %q", got)
	}
}

package spec_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/spec"
)

func TestProviderSpecMatchesSourceChecksum(t *testing.T) {
	raw, err := os.ReadFile("SOURCE.json")
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		ProviderSpecSHA256 string `json:"providerSpecSHA256"`
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	providerSpec, err := os.ReadFile("openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(providerSpec)); got != record.ProviderSpecSHA256 {
		t.Errorf("openapi.yaml SHA-256 = %s, SOURCE.json providerSpecSHA256 = %q", got, record.ProviderSpecSHA256)
	}
}

func TestValidationContractKeepsThePinnedDocumentIntact(t *testing.T) {
	raw, err := spec.Load()
	if err != nil {
		t.Fatal(err)
	}
	validation, err := spec.LoadForValidation()
	if err != nil {
		t.Fatal(err)
	}
	if got := webhookPagingParameters(t, validation); !maps.Equal(got, map[string]bool{"limit": true, "cursor": true}) {
		t.Fatalf("validation paging = %v", got)
	}
	if got := webhookPagingParameters(t, raw); !maps.Equal(got, map[string]bool{"limit": false, "cursor": false}) {
		t.Fatalf("pinned paging = %v", got)
	}
}

func webhookPagingParameters(t *testing.T, doc *openapi3.T) map[string]bool {
	t.Helper()
	const route = "/v1/regions/global/notifications/webhooks/{id}/deliveries"
	path := doc.Paths.Value(route)
	if path == nil || path.Get == nil {
		t.Fatalf("contract omitted GET %s", route)
	}
	paging := make(map[string]bool)
	for _, ref := range path.Get.Parameters {
		param := ref.Value
		if param != nil && param.In == openapi3.ParameterInQuery && (param.Name == "limit" || param.Name == "cursor") {
			paging[param.Name] = param.AllowEmptyValue
		}
	}
	return paging
}

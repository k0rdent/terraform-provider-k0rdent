// Package spec loads the pinned OpenAPI contract for fake API validation.
package spec

import (
	_ "embed"

	"github.com/getkin/kin-openapi/openapi3"
)

//go:embed openapi.yaml
var document []byte

// Load returns a fresh copy of the contract and resolves its local references.
func Load() (*openapi3.T, error) {
	return openapi3.NewLoader().LoadFromData(document)
}

// LoadForValidation includes exceptions from the API's parameter descriptions.
func LoadForValidation() (*openapi3.T, error) {
	doc, err := Load()
	if err != nil {
		return nil, err
	}
	// The webhook delivery endpoint treats an empty limit or cursor as absent.
	path := doc.Paths.Value("/v1/regions/global/notifications/webhooks/{id}/deliveries")
	if path != nil && path.Get != nil {
		for _, ref := range path.Get.Parameters {
			param := ref.Value
			if param != nil && param.In == openapi3.ParameterInQuery && (param.Name == "limit" || param.Name == "cursor") {
				param.AllowEmptyValue = true
			}
		}
	}
	return doc, nil
}

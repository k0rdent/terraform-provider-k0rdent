package fake

import (
	"net/http"
	"strings"
	"sync"

	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/legacy"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/spec"
)

// contractRouter reads the whole contract once per process. A test process starts
// hundreds of fakes, and nothing changes the router after this.
var contractRouter = sync.OnceValues(func() (routers.Router, error) {
	doc, err := spec.LoadForValidation()
	if err != nil {
		return nil, err
	}
	doc.Servers = nil
	return legacy.NewRouter(doc)
})

func contractRequests() (func(http.Handler) http.Handler, error) {
	router, err := contractRouter()
	if err != nil {
		return nil, err
	}
	options := &openapi3filter.Options{
		AuthenticationFunc:  openapi3filter.NoopAuthenticationFunc,
		SkipSettingDefaults: true,
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/v1/") {
				route, params, err := router.FindRoute(r)
				if err != nil {
					gatewayNoRoute(w)
					return
				}
				input := &openapi3filter.RequestValidationInput{Request: r, PathParams: params, Route: route, Options: options}
				if err := openapi3filter.ValidateRequest(r.Context(), input); err != nil {
					apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "request for "+route.Operation.OperationID+" violates the OpenAPI contract")
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}, nil
}

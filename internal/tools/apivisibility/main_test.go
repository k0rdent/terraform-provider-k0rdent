package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A contract with each shape that fooled a text search: the scalar and the
// block sequence form of x-visibility, each also with no description to fall
// back on, the description before operationId and after it, an operation
// whose two statements disagree, one with neither, a webhook, which has no
// path, and a schema property named operationId, which isn't an operation.
const contract = `openapi: 3.1.0
paths:
  /v1/pools:
    get:
      description: |
        Lists pools.

        **Visibility:** ` + "`public`" + ` (x-visibility)
      operationId: listAddressPools
      x-visibility: public
    post:
      operationId: createAddressPool
      description: |
        **Visibility:** ` + "`internal`" + ` (x-visibility)
      x-visibility:
        - internal
  /v1/pools/{id}:
    delete:
      operationId: deleteAddressPool
      x-visibility:
        - public
        - internal
      description: |
        **Visibility:** ` + "`internal`, `public`" + ` (x-visibility)
    patch:
      operationId: updateAddressPool
      x-visibility: internal
      description: |
        **Visibility:** ` + "`public`" + ` (x-visibility)
    put:
      operationId: replaceAddressPool
      description: Nothing about who may call it.
  /v1/pools/{id}/prefixes:
    get:
      operationId: listPoolPrefixes
      x-visibility:
        - public
        - internal
    post:
      operationId: addPoolPrefix
      x-visibility: internal
webhooks:
  delivery:
    post:
      operationId: deliverWebhookEvent
      x-visibility: internal
components:
  schemas:
    Event:
      properties:
        operationId:
          type: string
`

func TestVisibilityFromStructure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	spec := filepath.Join(dir, "openapi.yaml")
	if err := os.WriteFile(spec, []byte(contract), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SOURCE.json"), []byte(`{"releaseTag": "v9.9.9"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "visibility.json")
	var report bytes.Buffer
	if err := run(spec, out, &report); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	// The format Python's json.dump(indent=1, sort_keys=True) wrote, so a
	// regenerated file diffs only where the contract changed.
	want := `{
 "operations": {
  "addPoolPrefix": [
   "internal"
  ],
  "createAddressPool": [
   "internal"
  ],
  "deleteAddressPool": [
   "internal",
   "public"
  ],
  "deliverWebhookEvent": [
   "internal"
  ],
  "listAddressPools": [
   "public"
  ],
  "listPoolPrefixes": [
   "internal",
   "public"
  ],
  "updateAddressPool": [
   "internal"
  ]
 },
 "routes": {
  "addPoolPrefix": {
   "method": "POST",
   "path": "/v1/pools/{id}/prefixes"
  },
  "createAddressPool": {
   "method": "POST",
   "path": "/v1/pools"
  },
  "deleteAddressPool": {
   "method": "DELETE",
   "path": "/v1/pools/{id}"
  },
  "listAddressPools": {
   "method": "GET",
   "path": "/v1/pools"
  },
  "listPoolPrefixes": {
   "method": "GET",
   "path": "/v1/pools/{id}/prefixes"
  },
  "replaceAddressPool": {
   "method": "PUT",
   "path": "/v1/pools/{id}"
  },
  "updateAddressPool": {
   "method": "PATCH",
   "path": "/v1/pools/{id}"
  }
 },
 "source": {
  "releaseTag": "v9.9.9",
  "sha256": "` + sha(t, contract) + `"
 }
}
`
	if string(got) != want {
		t.Errorf("wrote\n%s\nwant\n%s", got, want)
	}
	for _, line := range []string{
		"operations: 7, routed: 7",
		"no method and path found: deliverWebhookEvent\n",
		"no visibility declared: replaceAddressPool\n",
		`updateAddressPool: x-visibility says ["internal"], its description says ["public"]`,
	} {
		if !strings.Contains(report.String(), line) {
			t.Errorf("the report doesn't say %q\n%s", line, report.String())
		}
	}
}

func sha(t *testing.T, s string) string {
	t.Helper()
	v, err := parse([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return v.Source.SHA256
}

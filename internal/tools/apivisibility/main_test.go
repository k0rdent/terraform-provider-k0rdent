package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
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
    head:
      operationId: describePoolPrefix
      description: |
        **Visibility:** ` + "`public`" + ` (x-visibility)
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
  "describePoolPrefix": [
   "public"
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
  "describePoolPrefix": {
   "method": "HEAD",
   "path": "/v1/pools/{id}/prefixes"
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
  "sha256": "` + fmt.Sprintf("%x", sha256.Sum256([]byte(contract))) + `"
 }
}
`
	if string(got) != want {
		t.Errorf("wrote\n%s\nwant\n%s", got, want)
	}
	for _, line := range []string{
		"operations: 8, routed: 8",
		"no method and path found: deliverWebhookEvent\n",
		"no visibility declared: replaceAddressPool\n",
		`updateAddressPool: x-visibility says ["internal"], its description says ["public"]`,
	} {
		if !strings.Contains(report.String(), line) {
			t.Errorf("the report doesn't say %q\n%s", line, report.String())
		}
	}
}

func TestVisibilityLinkedInputs(t *testing.T) {
	t.Parallel()
	dir, upstream := t.TempDir(), t.TempDir()
	for name, content := range map[string]string{"openapi.yaml": contract, "SOURCE.json": `{"releaseTag":"v9.9.9"}`} {
		target := filepath.Join(upstream, name)
		if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	var report bytes.Buffer
	if err := run(filepath.Join(dir, "openapi.yaml"), filepath.Join(dir, "visibility.json"), &report); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	output, err := root.ReadFile("visibility.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(output, []byte(`"releaseTag": "v9.9.9"`)) || !strings.Contains(report.String(), "operations: 8, routed: 8") {
		t.Errorf("linked inputs produced %s\n%s", report.String(), output)
	}
}

func TestVisibilityRefusesUnreadableSourceMetadata(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	spec := filepath.Join(dir, "openapi.yaml")
	if err := os.WriteFile(spec, []byte(contract), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "SOURCE.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "visibility.json")
	if err := os.WriteFile(out, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(spec, out, &bytes.Buffer{}); err == nil {
		t.Fatal("run accepted a directory named SOURCE.json")
	}
	got, err := os.ReadFile(out) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "keep\n" {
		t.Fatalf("unreadable source metadata changed the output to %q", got)
	}
}

package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// A prepared spec with two operations on one path, one on another, a
// path-level parameter, schemas reached directly, through another schema and
// through a discriminator mapping, one reached only by a dropped operation,
// two security schemes, and tags and tag groups for both sides of the cut.
const prepared = `openapi: 3.1.0
security:
  - bearer: []
tags:
  - name: pools
  - name: hosts
x-tagGroups:
  - name: Network
    tags: [pools]
  - name: Compute
    tags: [hosts]
paths:
  /v1/pools:
    parameters:
      - $ref: '#/components/parameters/Project'
    get:
      operationId: listPools
      tags: [pools]
      responses:
        "200":
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/PoolList'
    post:
      operationId: createPool
      tags: [pools]
      responses:
        "201":
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/CreatedPool'
  /v1/hosts:
    get:
      operationId: listHosts
      tags: [hosts]
      security:
        - apiKey: []
      responses:
        "200":
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/HostList'
components:
  parameters:
    Project:
      name: project
      in: query
  schemas:
    PoolList:
      type: array
      items:
        $ref: '#/components/schemas/Pool'
    Pool:
      oneOf:
        - type: object
      discriminator:
        propertyName: kind
        mapping:
          static: '#/components/schemas/StaticPool'
    StaticPool:
      type: object
    CreatedPool:
      type: object
    HostList:
      type: array
  securitySchemes:
    bearer:
      type: http
    apiKey:
      type: apiKey
`

// cut runs filter over the prepared spec with ops, and returns what it kept
// as plain values.
func cut(t *testing.T, ops ...string) (map[string]any, stats, error) {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(prepared), &doc); err != nil {
		t.Fatal(err)
	}
	keep := map[string]bool{}
	for _, op := range ops {
		keep[op] = true
	}
	st, err := filter(&doc, keep)
	if err != nil {
		return nil, st, err
	}
	var out map[string]any
	if err = doc.Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out, st, nil
}

func keys(v any) []string {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return ks
}

// list is v as a sequence, or nil.
func list(v any) []any {
	l, ok := v.([]any)
	if !ok {
		return nil
	}
	return l
}

func at(v any, path ...string) any {
	for _, p := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[p]
	}
	return v
}

func TestFilterKeepsTheNamedOperationsAndWhatTheyReach(t *testing.T) {
	t.Parallel()
	out, st, err := cut(t, "listPools")
	if err != nil {
		t.Fatal(err)
	}
	if st != (stats{operations: 1, paths: 1, components: 5}) {
		t.Errorf("stats = %+v, want 1 operation, 1 path, 5 components", st)
	}
	for _, c := range []struct {
		name string
		got  []string
		want []string
	}{
		// createPool's method goes, the path-level parameters stay.
		{"paths", keys(at(out, "paths")), []string{"/v1/pools"}},
		{"/v1/pools", keys(at(out, "paths", "/v1/pools")), []string{"get", "parameters"}},
		// Pool through PoolList, StaticPool through Pool's mapping.
		// CreatedPool and HostList are reached only by dropped operations.
		{"schemas", keys(at(out, "components", "schemas")), []string{"Pool", "PoolList", "StaticPool"}},
		{"parameters", keys(at(out, "components", "parameters")), []string{"Project"}},
		// bearer from the top-level security, apiKey only by listHosts.
		{"securitySchemes", keys(at(out, "components", "securitySchemes")), []string{"bearer"}},
	} {
		if !slices.Equal(c.got, c.want) {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
	if got := list(at(out, "tags")); len(got) != 1 || at(got[0], "name") != "pools" {
		t.Errorf("tags = %v, want only pools", got)
	}
	if got := list(at(out, "x-tagGroups")); len(got) != 1 || at(got[0], "name") != "Network" {
		t.Errorf("x-tagGroups = %v, want only Network", got)
	}
}

func TestFilterDropsAPathWithNoKeptOperation(t *testing.T) {
	t.Parallel()
	out, st, err := cut(t, "listHosts")
	if err != nil {
		t.Fatal(err)
	}
	if got := keys(at(out, "paths")); !slices.Equal(got, []string{"/v1/hosts"}) {
		t.Errorf("paths = %v, want only /v1/hosts", got)
	}
	if got := keys(at(out, "components")); !slices.Equal(got, []string{"schemas", "securitySchemes"}) {
		t.Errorf("components = %v, want the parameters section gone", got)
	}
	if got := keys(at(out, "components", "securitySchemes")); !slices.Equal(got, []string{"apiKey", "bearer"}) {
		t.Errorf("securitySchemes = %v, want apiKey and bearer", got)
	}
	if st.operations != 1 || st.paths != 1 {
		t.Errorf("stats = %+v, want 1 operation on 1 path", st)
	}
}

func TestFilterRefusesOperationsTheSpecDoesNotHave(t *testing.T) {
	t.Parallel()
	_, _, err := cut(t, "listPools", "listWidgets", "deleteWidget")
	if err == nil || err.Error() != "not in the prepared spec: deleteWidget, listWidgets" {
		t.Fatalf("err = %v, want both unknown names, sorted", err)
	}
}

func TestFilterPreservesTheTokenEndpointsAcceptedMediaTypes(t *testing.T) {
	t.Parallel()
	const raw = `paths:
  /token:
    post:
      operationId: mintToken
      requestBody:
        content:
          application/json: {}
          application/x-www-form-urlencoded: {}
      responses:
        "415":
          $ref: '#/components/responses/UnsupportedMediaType'
  /pools:
    post:
      operationId: createPool
      responses:
        "415":
          $ref: '#/components/responses/UnsupportedMediaType'
components:
  responses:
    UnsupportedMediaType:
      description: A JSON request is required.
      content:
        application/json:
          schema:
            $ref: '#/components/schemas/Error'
  schemas:
    Error: {type: object}
`
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	if _, err := filter(&doc, map[string]bool{"mintToken": true, "createPool": true}); err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := doc.Decode(&out); err != nil {
		t.Fatal(err)
	}
	token := at(out, "paths", "/token", "post", "responses", "415")
	description, ok := at(token, "description").(string)
	if !ok {
		t.Fatalf("token 415 has no description: %v", token)
	}
	for _, mediaType := range []string{"application/json", "application/x-www-form-urlencoded"} {
		if !strings.Contains(description, mediaType) {
			t.Errorf("token 415 description %q omits %s", description, mediaType)
		}
	}
	if got := at(token, "content", "application/json", "schema", "$ref"); got != "#/components/schemas/Error" {
		t.Errorf("token 415 response body schema = %v, want the shared Error schema", got)
	}
	if got := at(out, "paths", "/pools", "post", "responses", "415", "$ref"); got != "#/components/responses/UnsupportedMediaType" {
		t.Errorf("pool 415 response = %v, want its original shared response", got)
	}
}

func TestFilterPreservesTheUpstreamInlineToken415(t *testing.T) {
	t.Parallel()
	const raw = `paths:
  /token:
    post:
      operationId: mintToken
      requestBody:
        content:
          application/json: {}
          application/x-www-form-urlencoded: {}
      responses:
        "415":
          description: Use one of the supported token request media types.
          headers:
            X-Request-Id:
              schema: {type: string}
          content:
            application/json:
              schema: {type: object}
components:
  responses:
    UnsupportedMediaType:
      description: A JSON request is required.
      content:
        application/json:
          schema: {type: object}
`
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	var before, after map[string]any
	if err := doc.Decode(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := filter(&doc, map[string]bool{"mintToken": true}); err != nil {
		t.Fatal(err)
	}
	if err := doc.Decode(&after); err != nil {
		t.Fatal(err)
	}
	path := []string{"paths", "/token", "post", "responses", "415"}
	if got, want := at(after, path...), at(before, path...); !reflect.DeepEqual(got, want) {
		t.Errorf("filtered inline token 415 = %#v, want %#v", got, want)
	}
}

func TestReadOpsSkipsCommentsAndRefusesARepeat(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "operations.txt")
	if err := os.WriteFile(file, []byte("# pools\nlistPools\n\n  createPool  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ops, err := readOps(file)
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) != 2 || !ops["listPools"] || !ops["createPool"] {
		t.Errorf("ops = %v, want listPools and createPool", ops)
	}
	if err = os.WriteFile(file, []byte("listPools\nlistPools\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = readOps(file); err == nil || !strings.Contains(err.Error(), "lists listPools twice") {
		t.Errorf("err = %v, want a refusal of the repeat", err)
	}
}

// sync writes the filtered spec and records the prepared input and cut counts.
func TestSyncWritesTheCutAndItsSource(t *testing.T) {
	t.Parallel()
	from, dir := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(from, "spec", "prepared"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		preparedSpec: prepared,
		preparedInfo: `{"source": {"repo": "example/contracts", "asset": "openapi.yaml", "releaseTag": "v1.2.3", "sourceCommit": "abc", "sha256": "def"}}`,
	} {
		if err := os.WriteFile(filepath.Join(from, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	opsFile, out, sourceFile := filepath.Join(dir, "ops"), filepath.Join(dir, "openapi.yaml"), filepath.Join(dir, "SOURCE.json")
	if err := os.WriteFile(opsFile, []byte("listPools\ncreatePool\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sync(from, "0123abc", opsFile, out, sourceFile); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(sourceFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"repo"`, `"asset"`, `"clientsRepo"`} {
		if strings.Contains(string(raw), key) {
			t.Errorf("SOURCE.json includes the field %s", key)
		}
	}
	var rec source
	if err = json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	spec, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	want := source{
		ClientsCommit:      "0123abc",
		PreparedSpec:       "go/spec/prepared/openapi.yaml",
		PreparedSHA256:     fmt.Sprintf("%x", sha256.Sum256([]byte(prepared))),
		ProviderSpecSHA256: fmt.Sprintf("%x", sha256.Sum256(spec)),
		Contract:           contract{ReleaseTag: "v1.2.3", SourceCommit: "abc", SHA256: "def"},
		Operations:         2,
		Paths:              1,
		Components:         6,
	}
	if rec != want {
		t.Errorf("source = %+v, want %+v", rec, want)
	}
	var filtered map[string]any
	if err = yaml.Unmarshal(spec, &filtered); err != nil {
		t.Fatal(err)
	}
	if got := keys(at(filtered, "paths")); !slices.Equal(got, []string{"/v1/pools"}) {
		t.Errorf("written paths = %v, want only /v1/pools", got)
	}
	pool := at(filtered, "paths", "/v1/pools")
	if got := keys(pool); !slices.Equal(got, []string{"get", "parameters", "post"}) {
		t.Errorf("written /v1/pools entries = %v, want get, parameters, and post", got)
	}
	for _, op := range []struct{ method, id string }{{"get", "listPools"}, {"post", "createPool"}} {
		if got := at(pool, op.method, "operationId"); got != op.id {
			t.Errorf("%s operationId = %v, want %s", op.method, got, op.id)
		}
	}

	if err = sync(from, "", opsFile, out, sourceFile); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(sourceFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"clientsRepo"`, `"clientsCommit"`, `"preparedSpec"`} {
		if strings.Contains(string(raw), key) {
			t.Errorf("standalone SOURCE.json includes %s", key)
		}
	}
	var standalone source
	if err = json.Unmarshal(raw, &standalone); err != nil {
		t.Fatal(err)
	}
	want.ClientsCommit, want.PreparedSpec = "", ""
	if standalone != want {
		t.Errorf("standalone source = %+v, want %+v", standalone, want)
	}
}

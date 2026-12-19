package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/fakeserver"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func TestAccProviderConfig_APIKeyReadsTheCatalog(t *testing.T) {
	fakeOnly(t, "it uses the fake's per-run API key")
	t.Parallel()
	c := newCLIRun(t)
	secrets, err := fakeserver.ReadSecrets(filepath.Join(pipelineScratch, "fake-secrets.env"))
	if err != nil {
		t.Fatal(err)
	}
	key := secrets["FAKE_API_KEY"]
	if key == "" {
		t.Fatal("the fake did not provide an API key")
	}
	c.addEnv(provider.EnvVar("CLIENT_ID"), "")
	c.addEnv(provider.EnvVar("CLIENT_SECRET"), "")
	c.addEnv(provider.EnvVar("API_KEY"), key)
	c.write(fmt.Sprintf(`
data %[1]q "catalog" {
  id = %[2]q
}

output "catalog_id" {
  value = data.%[1]s.catalog.id
}
`, provider.ResourceName("cluster_type"), accClusterType))
	out, code := c.runCode("plan", "-detailed-exitcode")
	if code != 2 {
		t.Fatalf("API-key plan exited %d, want 2:\n%s", code, out)
	}
	mustSay(t, "API-key plan", out, "Authenticating with an API key", fmt.Sprintf("catalog_id = %q", accClusterType))
}

// TestAccProviderConfig_ConfiguredScopeAndCredentials is the configuration layer, as make plan-fake runs it:
// what the shipped binary exposes, and how it behaves when the credential is
// missing or wrong. make demo runs the resource lifecycle, always with a good
// credential, and this covers what it can't.
func TestAccProviderConfig_ConfiguredScopeAndCredentials(t *testing.T) { //nolint:paralleltest // it counts the mints in the shared fake's log
	if !againstFake(t) {
		return
	}
	const version = "0.0.0-verify"
	dir, name := t.TempDir(), provider.ProviderTypeName
	buildProvider(t, version, filepath.Join(dir, "bin", "terraform-provider-"+name))
	writeFile(t, filepath.Join(dir, "terraform.rc"), devRC(filepath.Join(dir, "bin")))
	writeFile(t, filepath.Join(dir, "main.tf"), fmt.Sprintf(`terraform {
  required_providers {
    %[1]s = { source = "%[2]s" }
  }
}

data "%[1]s_cluster_types" "catalog" {}

output "catalog_size" { value = length(data.%[1]s_cluster_types.catalog.cluster_types) }
`, name, provider.RegistryNamespace+"/"+name))
	id, secret := os.Getenv(provider.EnvVar("CLIENT_ID")), os.Getenv(provider.EnvVar("CLIENT_SECRET"))
	env := append(environWithout("TF_CLI_CONFIG_FILE", provider.EnvVar("CLIENT_ID"), provider.EnvVar("CLIENT_SECRET"), provider.EnvVar("API_KEY")),
		"TF_CLI_CONFIG_FILE="+filepath.Join(dir, "terraform.rc"))
	plan := func(more ...string) (string, error) {
		_, all, err := execIn(append(slices.Clip(env), more...), dir, "", os.Getenv("TF_ACC_TERRAFORM_PATH"), "plan", "-no-color")
		return string(all), err
	}
	// The product token comes after the CLI's own, as HashiCorp's SDK writes the header.
	ua := `ua="[^"]*terraform-provider-` + regexp.QuoteMeta(name+"/"+version) + `[^"]*"`

	step(t, "what the shipped binary exposes", func(t *testing.T) {
		out, _, err := execIn(env, dir, "", os.Getenv("TF_ACC_TERRAFORM_PATH"), "providers", "schema", "-json")
		var s tfjson.ProviderSchemas
		if err == nil {
			err = json.Unmarshal(out, &s)
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range schemaFindings(&s, name) {
			t.Error(f)
		}
	})
	step(t, "no credential", func(t *testing.T) {
		if out, err := plan(); err == nil || !strings.Contains(out, "No credential") {
			t.Fatalf("planning with no credential: %v\n%s", err, out)
		}
	})
	step(t, "a bad secret", func(t *testing.T) {
		mint := `POST /v1/regions/global/auth/token `
		before := fakeLogCount(t, mint)
		if out, err := plan(provider.EnvVar("CLIENT_ID")+"="+id, provider.EnvVar("CLIENT_SECRET")+"=k0r_wrong"); err == nil ||
			!regexp.MustCompile(`(?i)401|unauthorized`).MatchString(out) {
			t.Fatalf("planning with a bad secret: %v\n%s", err, out)
		}
		// A revoked credential answers 401 too, and a credential gets ten mints a minute.
		if n := fakeLogCount(t, mint) - before; n != 1 {
			t.Fatalf("a rejected mint was tried %d times, not once", n)
		}
	})
	step(t, "a good credential", func(t *testing.T) {
		if out, err := plan(provider.EnvVar("CLIENT_ID")+"="+id, provider.EnvVar("CLIENT_SECRET")+"="+secret); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if fakeLogCount(t, ua) == 0 {
			t.Error("no versioned provider user agent reached the fake")
		}
		if fakeLogCount(t, `GET /v1/regions/us-texas-1/compute/cluster-types `+ua+` auth=present`) == 0 {
			t.Error("the regional read did not carry the token minted on the global tier")
		}
	})
	// Any local account or browser page can reach loopback, so the fake serves only requests carrying this run's secret and Host.
	step(t, "what the fake refuses", func(t *testing.T) {
		u, err := url.Parse(endpoint)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			what, secret, header, value string
			want                        int
		}{
			{"the secret this repository used to publish", "k0r_fake_secret_for_local_verification_only", "", "", http.StatusUnauthorized},
			{"another host name, as a rebinding page makes", secret, "Host", "rebound.example:" + u.Port(), http.StatusForbidden},
			{"a request a browser made", secret, "Origin", "http://attacker.example", http.StatusForbidden},
			{"this run's own secret", secret, "", "", http.StatusOK},
		} {
			body, err := json.Marshal(map[string]string{"grant_type": "client_credentials", "client_id": id, "client_secret": c.secret})
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequest(http.MethodPost, endpoint+"/v1/regions/global/auth/token", strings.NewReader(string(body)))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			if c.header == "Host" {
				req.Host = c.value
			} else if c.header != "" {
				req.Header.Set(c.header, c.value)
			}
			resp, err := harnessHTTP.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != c.want {
				t.Errorf("%s: the fake answered %d, want %d", c.what, resp.StatusCode, c.want)
			}
		}
	})
}

// The fake logs each request before answering it. Wait until the pipe has
// carried a later probe to the file before counting earlier requests.
func fakeLogCount(t *testing.T, re string) int {
	t.Helper()
	marker := "/acceptance-log-probe/" + pipelineRandomHex(t, 8)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+marker, nil)
	if err != nil {
		t.Fatal(err)
	}
	reply, err := harnessHTTP.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = reply.Body.Close()
	if reply.StatusCode != http.StatusNotFound {
		t.Fatalf("request-log probe got status %d", reply.StatusCode)
	}
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		body, err := os.ReadFile(fakeLogPath)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(body, []byte(marker+" ")) {
			return len(regexp.MustCompile(re).FindAll(body, -1))
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("the fake's request-log probe did not reach the log file")
		}
	}
}

// schemaFindings holds the schema the CLI read from the shipped binary, the
// binary a user installs, to the provider's promises: every provider
// attribute optional, described and not sensitive, no credential and no
// organization in it, and every resource and data source named after the
// provider. A resource can't let a configuration set a credential either,
// and one the platform hands back is sensitive. A computed client_id is the
// public half of an issued credential, so it's allowed as long as nothing
// can set it.
func schemaFindings(s *tfjson.ProviderSchemas, name string) []string {
	if len(s.Schemas) != 1 {
		return []string{fmt.Sprintf("the CLI read %d provider schemas, not one: %v", len(s.Schemas), slices.Collect(maps.Keys(s.Schemas)))}
	}
	var found []string
	for _, p := range s.Schemas {
		attrs := p.ConfigSchema.Block.Attributes
		if got := slices.Sorted(maps.Keys(attrs)); !slices.Equal(got, []string{"adopt_only", "api_version", "default_tags", "delete_nonempty_projects", "endpoint", "operation_timeout", "poll_interval", "project", "region"}) {
			found = append(found, fmt.Sprintf("the provider's attributes are %v", got))
		}
		for n := range p.ConfigSchema.Block.NestedBlocks {
			found = append(found, "the provider declares nested block "+n)
		}
		for n, a := range attrs {
			if !a.Optional || a.Sensitive || a.Description == "" {
				found = append(found, fmt.Sprintf("provider attribute %s: optional %t, sensitive %t, described %t", n, a.Optional, a.Sensitive, a.Description != ""))
			}
		}
		for _, n := range []string{"organization", "org", "tenant", "token", "api_key", "client_id", "client_secret", "credentials", "credentials_file"} {
			if attrs[n] != nil {
				found = append(found, "the provider exposes "+n)
			}
		}
		for kind, entries := range map[string]map[string]*tfjson.Schema{"resource": p.ResourceSchemas, "data source": p.DataSourceSchemas} {
			if len(entries) == 0 {
				found = append(found, "the provider registers no "+kind)
			}
			for entry, body := range entries {
				if !strings.HasPrefix(entry, name+"_") {
					found = append(found, fmt.Sprintf("%s %s does not start with %s_", kind, entry, name))
				}
				for _, n := range []string{"token", "api_key", "client_id", "client_secret", "credentials"} {
					switch a := body.Block.Attributes[n]; {
					case a == nil:
					case a.Optional || a.Required:
						found = append(found, fmt.Sprintf("%s %s lets a configuration set %s", kind, entry, n))
					case n != "client_id" && !a.Sensitive:
						found = append(found, fmt.Sprintf("%s %s returns %s unmarked", kind, entry, n))
					}
				}
			}
		}
	}
	slices.Sort(found)
	return found
}

// Each promise the shipped schema keeps fails on its own when broken.
func TestSchemaFindings(t *testing.T) {
	t.Parallel()
	attr := func(a tfjson.SchemaAttribute) *tfjson.SchemaAttribute { return &a }
	good := func() *tfjson.ProviderSchemas {
		attrs := map[string]*tfjson.SchemaAttribute{}
		for _, n := range []string{"adopt_only", "api_version", "default_tags", "delete_nonempty_projects", "endpoint", "operation_timeout", "poll_interval", "project", "region"} {
			attrs[n] = attr(tfjson.SchemaAttribute{Optional: true, Description: "d"})
		}
		block := func(a map[string]*tfjson.SchemaAttribute) *tfjson.Schema {
			return &tfjson.Schema{Block: &tfjson.SchemaBlock{Attributes: a}}
		}
		return &tfjson.ProviderSchemas{Schemas: map[string]*tfjson.ProviderSchema{"x/p": {
			ConfigSchema:      block(attrs),
			ResourceSchemas:   map[string]*tfjson.Schema{"p_sa": block(map[string]*tfjson.SchemaAttribute{"client_id": attr(tfjson.SchemaAttribute{Computed: true})})},
			DataSourceSchemas: map[string]*tfjson.Schema{"p_list": block(nil)},
		}}}
	}
	if found := schemaFindings(good(), "p"); len(found) > 0 {
		t.Fatalf("a schema that keeps every promise: %q", found)
	}
	for want, edit := range map[string]func(*tfjson.ProviderSchema){
		"the provider's attributes are":             func(p *tfjson.ProviderSchema) { delete(p.ConfigSchema.Block.Attributes, "region") },
		"provider attribute region: optional false": func(p *tfjson.ProviderSchema) { p.ConfigSchema.Block.Attributes["region"].Optional = false },
		"sensitive true":                            func(p *tfjson.ProviderSchema) { p.ConfigSchema.Block.Attributes["region"].Sensitive = true },
		"described false":                           func(p *tfjson.ProviderSchema) { p.ConfigSchema.Block.Attributes["region"].Description = "" },
		"the provider exposes organization": func(p *tfjson.ProviderSchema) {
			p.ConfigSchema.Block.Attributes["organization"] = attr(tfjson.SchemaAttribute{Optional: true, Description: "d"})
		},
		"the provider declares nested block credentials": func(p *tfjson.ProviderSchema) {
			p.ConfigSchema.Block.NestedBlocks = map[string]*tfjson.SchemaBlockType{"credentials": {
				Block: &tfjson.SchemaBlock{Attributes: map[string]*tfjson.SchemaAttribute{
					"client_secret": attr(tfjson.SchemaAttribute{Optional: true, Description: "d"}),
				}},
			}}
		},
		"the provider registers no data source": func(p *tfjson.ProviderSchema) { p.DataSourceSchemas = nil },
		"resource q_sa does not start with p_":  func(p *tfjson.ProviderSchema) { p.ResourceSchemas["q_sa"] = p.ResourceSchemas["p_sa"] },
		"resource p_sa lets a configuration set client_id": func(p *tfjson.ProviderSchema) {
			p.ResourceSchemas["p_sa"].Block.Attributes["client_id"].Optional = true
		},
		"resource p_sa returns token unmarked": func(p *tfjson.ProviderSchema) {
			p.ResourceSchemas["p_sa"].Block.Attributes["token"] = attr(tfjson.SchemaAttribute{Computed: true})
		},
	} {
		s := good()
		edit(s.Schemas["x/p"])
		if found := strings.Join(schemaFindings(s, "p"), "\n"); !strings.Contains(found, want) {
			t.Errorf("found %q, want %q", found, want)
		}
	}
	s := good()
	s.Schemas["y/p"] = s.Schemas["x/p"]
	if found := schemaFindings(s, "p"); len(found) != 1 || !strings.Contains(found[0], "2 provider schemas") {
		t.Errorf("two providers: %q", found)
	}
}

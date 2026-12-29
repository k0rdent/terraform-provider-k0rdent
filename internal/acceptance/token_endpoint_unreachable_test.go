package acceptance

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/action"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/ephemeral"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// lookupArguments holds what each data source needs before it sends a request.
var lookupArguments = map[string]string{
	"address_pool":                `id = "pool"`,
	"address_pools":               "",
	"cluster_kubeconfig":          `cluster_id = "one"`,
	"cluster_type":                `id = "gpu-training"`,
	"cluster_type_version":        `cluster_type = "gpu-training"` + "\n" + `version_id = "0f8fad5b-d9cb-469f-a165-70867728950e"`,
	"cluster_type_versions":       `cluster_type = "gpu-training"`,
	"cluster_types":               "",
	"effective_security_groups":   `object_kind = "cluster"` + "\n" + `object_id = "one"`,
	"file_store":                  `id = "one"`,
	"instance":                    `id = "inst-0123456789abcdef0123456789abcdef"`,
	"instance_group":              `id = "one"`,
	"instances":                   "",
	"kubernetes_cluster":          `id = "one"`,
	"kubernetes_clusters":         `id = "one"`,
	"network":                     `id = "one"`,
	"networks":                    "",
	"organization":                `id = "org-example"`,
	"organizations":               "",
	"project":                     `id = "one"`,
	"project_quota":               `organization_id = "org-example"` + "\n" + `project_id = "one"`,
	"projects":                    "",
	"regions":                     "",
	"roles":                       `organization_id = "org-example"`,
	"security_group":              `id = "one"`,
	"security_groups":             "",
	"service_account":             `organization_id = "org-example"` + "\n" + `id = "robot"`,
	"service_account_credentials": `organization_id = "org-example"` + "\n" + `service_account_id = "robot"`,
	"service_accounts":            `organization_id = "org-example"`,
	"share_type":                  `id = "general"`,
	"share_types":                 "",
	"subnet":                      `id = "one"` + "\n" + `network = "one"`,
	"subnets":                     `network = "one"`,
	"tenant_quota":                `organization_id = "org-example"`,
	"vpc":                         `id = "vpc-one"`,
	"vpc_peering":                 `id = "one"` + "\n" + `vpc = "vpc-one"`,
	"vpc_peerings":                `vpc = "vpc-one"`,
	"vpcs":                        "",
	"webhook_deliveries":          `subscription_id = "0f8fad5b-d9cb-469f-a165-70867728950e"`,
	"webhook_subscription":        `id = "0f8fad5b-d9cb-469f-a165-70867728950e"`,
	"webhook_subscriptions":       "",
}

const mintAdviceText = "Check the configured endpoint and try again."

// closedAddress uses the discard port, which the test expects to be closed.
const closedAddress = "127.0.0.1:9"

// eachErrorSays checks every error in out, and returns the object each is about.
func eachErrorSays(t *testing.T, out string, wants ...string) map[string]bool {
	t.Helper()
	about := regexp.MustCompile(`with ([\w.]+),`)
	found := map[string]bool{}
	for _, text := range strings.Split(out, "Error: ")[1:] {
		at := "an error with no address"
		if m := about.FindStringSubmatch(text); m != nil {
			at = m[1]
		}
		found[at] = true
		mustSay(t, at, text, wants...)
		if strings.Contains(text, "answered .") {
			t.Errorf("%s reports an answer the platform never gave:\n%s", at, text)
		}
	}
	return found
}

// TestAccTokenEndpointUnreachable_EveryObjectSaysWhy checks that each client
// reports why the token request failed, even when a lookup is the first request
// to an incorrect endpoint.
func TestAccTokenEndpointUnreachable_EveryObjectSaysWhy(t *testing.T) {
	fakeOnly(t, "it points the provider at a port nothing listens on")
	t.Parallel()
	ctx := context.Background()
	p := provider.New("acc")()

	var config strings.Builder
	var want []string
	for _, factory := range p.DataSources(ctx) {
		var md datasource.MetadataResponse
		factory().Metadata(ctx, datasource.MetadataRequest{ProviderTypeName: provider.ProviderTypeName}, &md)
		arguments, ok := lookupArguments[strings.TrimPrefix(md.TypeName, provider.ProviderTypeName+"_")]
		if !ok {
			t.Errorf("%s has no arguments here, so it isn't checked", md.TypeName)
			continue
		}
		fmt.Fprintf(&config, "data %q \"x\" {\n%s\n}\n", md.TypeName, arguments)
		want = append(want, "data."+md.TypeName+".x")
	}
	for _, factory := range p.EphemeralResources(ctx) {
		var md ephemeral.MetadataResponse
		factory().Metadata(ctx, ephemeral.MetadataRequest{ProviderTypeName: provider.ProviderTypeName}, &md)
		fmt.Fprintf(&config, "ephemeral %q \"x\" {\ncluster_id = \"one\"\n}\n", md.TypeName)
		want = append(want, "ephemeral."+md.TypeName+".x")
	}

	unreachable := func(t *testing.T, config string) *cliRun {
		t.Helper()
		c := newCLIRun(t)
		c.addEnv(provider.EnvVar("ENDPOINT"), "https://"+closedAddress)
		c.write(formatHCL(config))
		return c
	}
	out, ok := unreachable(t, config.String()).run("plan", "-parallelism=50")
	if ok {
		t.Fatalf("the plan reached an endpoint nothing listens on:\n%s", out)
	}
	found := eachErrorSays(t, out, "connection refused", mintAdviceText)
	for _, at := range want {
		if !found[at] {
			t.Errorf("no error is about %s:\n%s", at, out)
		}
	}

	t.Run("list resources", func(t *testing.T) {
		terraformForQuery(t)
		c := unreachable(t, "")
		writeFile(t, c.dir+"/found.tfquery.hcl", queryFile())
		out, ok := c.run("query")
		if ok {
			t.Fatalf("the query reached an endpoint nothing listens on:\n%s", out)
		}
		eachErrorSays(t, out, "connection refused", mintAdviceText)
		for typ := range queryBlocks() {
			if !strings.Contains(out, "list."+typ+".found") {
				t.Errorf("no error is about %s:\n%s", typ, out)
			}
		}
	})

	t.Run("actions", func(t *testing.T) {
		terraformForQuery(t)
		arguments := map[string]string{
			"cluster_cancel_operation": `cluster_id = "one"`,
			"instance_power":           `instance_id = "inst-0123456789abcdef0123456789abcdef"` + "\n" + `action = "powerCycle"`,
		}
		for _, factory := range p.Actions(ctx) {
			var md action.MetadataResponse
			factory().Metadata(ctx, action.MetadataRequest{ProviderTypeName: provider.ProviderTypeName}, &md)
			config, ok := arguments[strings.TrimPrefix(md.TypeName, provider.ProviderTypeName+"_")]
			if !ok {
				t.Errorf("%s has no arguments here, so it isn't checked", md.TypeName)
				continue
			}
			c := unreachable(t, fmt.Sprintf("action %q \"x\" {\nconfig {\n%s\n}\n}\n", md.TypeName, config))
			out, ok := c.run("apply", "-auto-approve", "-invoke=action."+md.TypeName+".x")
			if ok {
				t.Fatalf("%s reached an endpoint nothing listens on:\n%s", md.TypeName, out)
			}
			if len(eachErrorSays(t, out, "connection refused", mintAdviceText)) == 0 {
				t.Errorf("%s reported no error:\n%s", md.TypeName, out)
			}
		}
	})

	t.Run("resources", func(t *testing.T) {
		// Each one stands alone, or a failed create would hide those after it.
		seed, _, _ := strings.Cut(querySeed("https://hooks.example.com/x"), "output \"webhook\"")
		seed = regexp.MustCompile(`(?m)^\s*depends_on .*$`).ReplaceAllString(seed, "")
		seed = regexp.MustCompile(`k0rdent_\w+\.seed\.id`).ReplaceAllString(seed, `"one"`)
		out, ok := unreachable(t, seed).run("apply", "-auto-approve", "-parallelism=20")
		if ok {
			t.Fatalf("the apply reached an endpoint nothing listens on:\n%s", out)
		}
		found := eachErrorSays(t, out, "connection refused", mintAdviceText)
		for _, factory := range p.Resources(ctx) {
			var md fwresource.MetadataResponse
			factory().Metadata(ctx, fwresource.MetadataRequest{ProviderTypeName: provider.ProviderTypeName}, &md)
			if !found[md.TypeName+".seed"] {
				t.Errorf("no error is about %s:\n%s", md.TypeName, out)
			}
		}
	})
}

func TestAccTokenEndpointUnreachable_NamesTheCause(t *testing.T) {
	fakeOnly(t, "it points the provider at endpoints that can't answer")
	t.Parallel()
	untrusted := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(untrusted.Close)
	proxyAnswering := func(status int) string {
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		t.Cleanup(proxy.Close)
		return "http://user:s3cr3t-proxy@" + proxy.Listener.Addr().String()
	}
	for name, tc := range map[string]struct {
		endpoint, proxy string
		wants           []string
	}{
		"unknown host":          {"https://api.nonexistent.invalid", "", []string{"no such host", mintAdviceText}},
		"untrusted certificate": {untrusted.URL, "", []string{"certificate", "This machine can't verify the endpoint's certificate."}},
		"proxy that's down": {
			"https://api.nonexistent.invalid", "http://user:s3cr3t-proxy@" + closedAddress,
			[]string{"proxyconnect", "connection refused", "Check the address in HTTPS_PROXY"},
		},
		"proxy with an untrusted certificate": {
			"https://api.nonexistent.invalid", "https://user:s3cr3t-proxy@" + untrusted.Listener.Addr().String(),
			[]string{"This machine can't verify the proxy's certificate."},
		},
		"proxy that refuses the host": {
			"https://api.nonexistent.invalid", proxyAnswering(http.StatusForbidden),
			[]string{"the proxy answered 403 Forbidden", "Check that the proxy's rules allow the endpoint's host."},
		},
		"proxy that wants a password": {
			"https://api.nonexistent.invalid", proxyAnswering(http.StatusProxyAuthRequired),
			[]string{"the proxy answered 407 Proxy Authentication Required", "The proxy needs a user name and password"},
		},
		"proxy that can't reach the host": {
			"https://api.nonexistent.invalid", proxyAnswering(http.StatusBadGateway),
			[]string{"the proxy answered 502 Bad Gateway", "couldn't reach the endpoint"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			c.addEnv(provider.EnvVar("ENDPOINT"), tc.endpoint)
			c.addEnv("HTTPS_PROXY", tc.proxy)
			// Only a loopback endpoint may poll faster.
			c.addEnv(provider.EnvVar("POLL_INTERVAL"), "1s")
			c.write(formatHCL(fmt.Sprintf("data %q \"x\" {}\ndata %q \"x\" {\nid = \"one\"\n}\n", provider.ResourceName("regions"), networkType)))
			out, ok := c.run("plan")
			if ok {
				t.Fatalf("the plan passed:\n%s", out)
			}
			if found := eachErrorSays(t, out, tc.wants...); len(found) != 2 {
				t.Errorf("%d errors, want one for each lookup:\n%s", len(found), out)
			}
			if strings.Contains(out, "s3cr3t-proxy") {
				t.Errorf("the output has the proxy's password:\n%s", out)
			}
		})
	}
}

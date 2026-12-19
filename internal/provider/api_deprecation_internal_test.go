package provider

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
)

func TestPlatformDeprecationHeadersWarnOncePerOperationAndRun(t *testing.T) {
	server, secret := deprecationHeaderFake(t, nil)
	for range 2 {
		protocol, schemas := deprecationHeaderProtocol(t, server.URL, secret.id, secret.key)
		regions := readDeprecationDataSource(t, protocol, schemas, regionsDataSourceSuffix)
		assertPlatformDeprecationWarning(t, regions, "listRegions",
			"Deprecation date 2023-06-30T23:59:59Z", "Sunset date 2033-12-31T23:59:59Z")
		for _, unwanted := range []string{secret.key, "unregistered123", "unregistered456", "unregistered789", "/pagination", "/duplicate", "/title", "/anchored", unregisteredNoticePath} {
			if strings.Contains(protocolDiagnosticText(regions), unwanted) {
				t.Errorf("unexpected %q in %s", unwanted, protocolDiagnosticText(regions))
			}
		}

		again := readDeprecationDataSource(t, protocol, schemas, regionsDataSourceSuffix)
		if strings.Contains(protocolDiagnosticText(again), "listRegions") {
			t.Fatalf("repeated API operation warned again: %s", protocolDiagnosticText(again))
		}

		types := readDeprecationDataSource(t, protocol, schemas, clusterTypesDataSourceSuffix)
		assertPlatformDeprecationWarning(t, types, "listClusterTypes", "Sunset date 2033-12-31T23:59:59Z")
	}
}

func TestPlatformDeprecationLinkTargets(t *testing.T) {
	finalRequest := httptest.NewRequest(http.MethodGet, "https://response.example/moved/v2/regions", nil)
	for _, tc := range []struct {
		name     string
		target   string
		response *http.Request
	}{
		{name: "unregistered userinfo", target: "https://user:unregistered123@platform.example/private"},
		{name: "network path to another host", target: "//other.example/network?ticket=unregistered456#private"},
		{name: "absolute link to another host", target: "https://other.example/absolute"},
		{name: "different scheme", target: "http://platform.example/insecure"},
		{name: "different port", target: "https://platform.example:444/other-port"},
		{name: "relative to response URL", target: "policy?ticket=unregistered789#private", response: finalRequest},
		{name: "original host differs from response host", target: "https://platform.example/original", response: finalRequest},
		{name: "same host network path", target: "//platform.example/policy?#private"},
		{name: "response without request URL", target: "policy", response: &http.Request{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := http.Header{
				"Deprecation": {"@1688169599"},
				"Sunset":      {"Sat, 31 Dec 2033 23:59:59 GMT"},
				"Link":        {"<" + tc.target + `>; rel="deprecation"`},
			}
			transport := retryTransportFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: header, Body: http.NoBody, Request: tc.response}, nil
			})
			client, err := k0rdent.NewClient("https://platform.example", k0rdent.WithHTTPClient(
				&http.Client{Transport: loggingTransport{base: transport}},
			))
			if err != nil {
				t.Fatal(err)
			}
			var notices platformDeprecations
			resp, err := client.ListRegions(notices.context(t.Context()))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()

			assertPlatformDeprecationWarning(t, notices.warnings(), "listRegions",
				"Deprecation date 2023-06-30T23:59:59Z", "Sunset date 2033-12-31T23:59:59Z")
		})
	}
}

func TestPlatformDeprecationDateFields(t *testing.T) {
	for _, tc := range []struct {
		name   string
		dates  []string
		sunset string
		want   string
	}{
		{name: "leading zeros", dates: []string{"@000001688169599"}, want: "Deprecation date 2023-06-30T23:59:59Z"},
		{name: "negative", dates: []string{"@-0001"}, want: "Deprecation date 1969-12-31T23:59:59Z"},
		{name: "epoch", dates: []string{"@0"}, want: "Deprecation date 1970-01-01T00:00:00Z"},
		{name: "parameters", dates: []string{`@1688169599;source=platform;flag;name="a,b;c";seen=@-1;label=%"caf%c3%a9"`}, want: "Deprecation date 2023-06-30T23:59:59Z"},
		{name: "plus sign", dates: []string{"@+1688169599"}},
		{name: "sixteen digits", dates: []string{"@1234567890123456"}},
		{name: "sixteen leading digits", dates: []string{"@0000000000000001"}},
		{name: "integer overflow", dates: []string{"@9223372036854775808"}},
		{name: "invalid parameter", dates: []string{"@1688169599;source="}},
		{name: "bare integer", dates: []string{"1688169599"}},
		{name: "fractional date", dates: []string{"@1688169599.0"}},
		{name: "malformed date", dates: []string{"@yesterday"}},
		{name: "duplicate lines", dates: []string{"@1688169599", "@1688169600"}},
		{name: "duplicate identical lines", dates: []string{"@1688169599", "@1688169599"}},
		{name: "coalesced lines", dates: []string{"@1688169599, @1688169600"}},
		{name: "invalid date with valid sunset", dates: []string{"@oops"}, sunset: "Sat, 31 Dec 2033 23:59:59 GMT", want: "Sunset date 2033-12-31T23:59:59Z"},
		{name: "obsolete HTTP date", sunset: "Sun Nov  6 08:49:37 1994", want: "Sunset date 1994-11-06T08:49:37Z"},
		{name: "malformed sunset", sunset: "2033-12-31T23:59:59Z"},
		{name: "link alone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, secret := deprecationHeaderFake(t, func(header http.Header) {
				header["Deprecation"] = tc.dates
				if tc.sunset != "" {
					header.Set("Sunset", tc.sunset)
				}
				header.Set("Link", "<"+unregisteredNoticePath+">; rel=deprecation")
			})
			protocol, schemas := deprecationHeaderProtocol(t, server.URL, secret.id, secret.key)
			diags := readDeprecationDataSource(t, protocol, schemas, regionsDataSourceSuffix)
			if tc.want == "" {
				if len(diags) != 0 {
					t.Fatalf("invalid fields issued a warning: %s", protocolDiagnosticText(diags))
				}
				return
			}
			assertPlatformDeprecationWarning(t, diags, "listRegions", tc.want)
		})
	}
}

type deprecationFakeCredentials struct{ id, key string }

const unregisteredNoticePath = "/policy/unregistered-path-secret-7319"

func deprecationHeaderFake(t *testing.T, regionHeaders func(http.Header)) (*httptest.Server, deprecationFakeCredentials) {
	t.Helper()
	platform, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	id, key := platform.ServiceAccount()
	endpoint, err := url.Parse(platform.Endpoint())
	if err != nil {
		t.Fatal(err)
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(req *httputil.ProxyRequest) {
			req.SetURL(endpoint)
			req.Out.Host = endpoint.Host
		},
		Transport: platform,
	}
	server := httptest.NewUnstartedServer(proxy)
	proxy.ModifyResponse = func(resp *http.Response) error {
		switch resp.Request.URL.Path {
		case "/v1/regions":
			if regionHeaders != nil {
				regionHeaders(resp.Header)
				break
			}
			resp.Header.Set("Deprecation", "@1688169599")
			resp.Header.Set("Sunset", "Sat, 31 Dec 2033 23:59:59 GMT")
			resp.Header.Add("Link", `</pagination?cursor=2>; rel="next", <`+server.URL+`/regions?access=unregistered123#unregistered456>; REL="next DEPRECATION"`)
			resp.Header.Add("Link", `<`+server.URL+`/retirement,details>; title="details, with \"quotes\""; rel=sunset, </retirement/`+key+`>; rel=sunset`)
			resp.Header.Add("Link", `</duplicate>; rel=next; rel=deprecation, </title>; title="rel=sunset, unregistered789"; rel=next`)
			resp.Header.Add("Link", `<../policy?sig=unregistered123#unregistered456>; rel=deprecation, </anchored>; rel=sunset; anchor="/unrelated"`)
			resp.Header.Add("Link", "<"+unregisteredNoticePath+">; rel=deprecation")
		case "/v1/regions/us-texas-1/compute/cluster-types":
			resp.Header.Set("Sunset", "Sat, 31 Dec 2033 23:59:59 GMT")
		}
		return nil
	}
	server.Start()
	t.Cleanup(server.Close)
	return server, deprecationFakeCredentials{id, key}
}

func deprecationHeaderProtocol(t *testing.T, endpoint, id, secret string) (tfprotov6.ProviderServer, *tfprotov6.GetProviderSchemaResponse) {
	t.Helper()
	env := saEnv(map[string]string{EnvVar(envClientID): id, EnvVar(envClientSecret): secret})
	protocol := WrapProtocolServer(providerserver.NewProtocol6(&aiProvider{version: "test", lookupEnv: envMap(env)})())
	schemas, err := protocol.GetProviderSchema(t.Context(), &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	config := nullObjectWith(t, schemas.Provider.ValueType(), map[string]string{
		"endpoint": endpoint, "region": "us-texas-1", "project": "demo",
	})
	resp, err := protocol.ConfigureProvider(t.Context(), &tfprotov6.ConfigureProviderRequest{Config: config})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Diagnostics) != 0 {
		t.Fatalf("configure diagnostics: %s", protocolDiagnosticText(resp.Diagnostics))
	}
	return protocol, schemas
}

func readDeprecationDataSource(t *testing.T, protocol tfprotov6.ProviderServer, schemas *tfprotov6.GetProviderSchemaResponse, suffix string) []*tfprotov6.Diagnostic {
	t.Helper()
	name := ResourceName(suffix)
	resp, err := protocol.ReadDataSource(t.Context(), &tfprotov6.ReadDataSourceRequest{
		TypeName: name, Config: nullObjectWith(t, schemas.DataSourceSchemas[name].ValueType(), nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	if errs := diagnosticErrors(resp.Diagnostics); len(errs) > 0 {
		t.Fatalf("read failed: %v", errs)
	}
	return resp.Diagnostics
}

func assertPlatformDeprecationWarning(t *testing.T, diags []*tfprotov6.Diagnostic, operation string, dates ...string) {
	t.Helper()
	if len(diags) != 1 || diags[0].Severity != tfprotov6.DiagnosticSeverityWarning {
		t.Fatalf("expected one platform deprecation warning, got %s", protocolDiagnosticText(diags))
	}
	if want := "Platform published a deprecation notice for " + operation; diags[0].Summary != want {
		t.Errorf("warning summary = %q, want %q", diags[0].Summary, want)
	}
	if want := strings.Join(dates, "\n"); diags[0].Detail != want {
		t.Errorf("warning detail = %q, want %q", diags[0].Detail, want)
	}
}

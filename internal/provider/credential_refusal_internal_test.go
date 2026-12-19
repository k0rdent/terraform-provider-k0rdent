package provider

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	dschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	fwprovider "github.com/hashicorp/terraform-plugin-framework/provider"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// mintAnswering is a platform whose token endpoint answers status with body,
// and whose operations all answer 401, so a test can tell which of the two a
// diagnostic is about.
func mintAnswering(t *testing.T, status int, body string) *k0rdent.ClientWithResponses {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/regions/global/auth/token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Kong-Request-Id", "rid-mint")
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, body)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Kong-Request-Id", "rid-op")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprint(w, `{"error":{"code":401,"message":"token is not active"}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client, err := k0rdent.New(srv.URL,
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential("sa", "secret", nil)),
		k0rdent.WithTransport(testTransport(t)))
	if err != nil {
		t.Fatal(err)
	}
	return client
}

const goodMint = `{"access_token":"tok","token_type":"Bearer","expires_in":900}`

// A revoked or wrong credential fails every operation with a 401, and the
// diagnostic has to say it's the credential, not the cluster, or an operator
// goes looking for a problem with the resource. A mint that failed for some
// other reason mustn't be blamed on the credential.
func TestAMintFailureSaysItIsAboutTheCredential(t *testing.T) {
	cases := []struct {
		name, body             string
		code                   int
		wantSummary, wantInDet string
		wantNotInDet           string
	}{
		{name: "the credential is refused", code: http.StatusUnauthorized,
			body:        `{"error":{"code":401,"message":"invalid_client"}}`,
			wantSummary: "Could not create the cluster because the platform refused the provider's credential",
			wantInDet:   "invalid_client"},
		{name: "the credential isn't allowed the token", code: http.StatusForbidden,
			body:        `{"error":{"code":403,"message":"non-interactive principals may not mint","reason":"NON_INTERACTIVE_PRINCIPAL"}}`,
			wantSummary: "Could not create the cluster because the platform refused the provider's credential",
			wantInDet:   "NON_INTERACTIVE_PRINCIPAL"},
		{name: "the mint is unavailable", code: http.StatusServiceUnavailable,
			body:         `{"error":{"code":503,"message":"identity provider unavailable"}}`,
			wantSummary:  "Could not create the cluster because the provider couldn't get an access token",
			wantInDet:    "identity provider unavailable",
			wantNotInDet: "refused"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client := mintAnswering(t, c.code, c.body)
			_, err := client.ListClusterTypesWithResponse(context.Background(), "us-texas-1", nil)
			if err == nil {
				t.Fatal("the read succeeded despite the mint failing")
			}
			for _, raise := range mintErrorReporters(err) {
				var diags diag.Diagnostics
				raise(&diags)
				checkMintRefusal(t, c.wantSummary, c.wantInDet, c.wantNotInDet, diags)
			}
		})
	}
}

func TestUnreadableMintResponsesKeepTheCauseInDiagnostics(t *testing.T) {
	const summary = "Could not create the cluster because the provider couldn't get an access token"
	for _, c := range []struct {
		name, body, cause string
	}{
		{name: "malformed JSON", body: `{`, cause: "unexpected end of JSON input"},
		{name: "null body", body: `null`, cause: "token endpoint returned null"},
		{name: "validation failure", body: `{"token_type":"Bearer","expires_in":900}`, cause: "no access_token"},
	} {
		t.Run(c.name, func(t *testing.T) {
			client := mintAnswering(t, http.StatusOK, c.body)
			_, err := client.ListClusterTypesWithResponse(context.Background(), "us-texas-1", nil)
			if err == nil {
				t.Fatal("the read succeeded despite the unreadable mint response")
			}
			for _, raise := range mintErrorReporters(err) {
				var diags diag.Diagnostics
				raise(&diags)
				checkMintRefusal(t, summary, c.cause, "", diags)
			}
		})
	}
}

func TestTruncatedMintResponseExplainsTheReadFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/regions/global/auth/token" {
			t.Errorf("unexpected request to %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Kong-Request-Id", "rid-mint")
		w.Header().Set("Content-Length", "200")
		if _, err := io.WriteString(w, `{"access_token":"partial-private-token`); err != nil {
			t.Errorf("writing the partial mint response: %v", err)
		}
	}))
	defer srv.Close()
	client, err := k0rdent.New(srv.URL,
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential("sa", "secret", nil)),
		k0rdent.WithTransport(testTransport(t)))
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.ListRegionsWithResponse(t.Context())
	if err == nil {
		t.Fatal("mint accepted a truncated response")
	}
	const summary = "Could not create the cluster because the provider couldn't get an access token"
	for _, raise := range mintErrorReporters(err) {
		var diags diag.Diagnostics
		raise(&diags)
		checkMintRefusal(t, summary, "could not read the token response: unexpected EOF", "partial-private-token", diags)
		if !strings.Contains(diags[0].Detail(), "If it keeps failing") {
			t.Errorf("mint read diagnostic missing advice: %s", diags[0].Detail())
		}
	}
}

func TestUnreadableMintResponsesOmitDecodeValues(t *testing.T) {
	for _, c := range []struct {
		name, body, private string
		want                []string
	}{
		{name: "numeric access token", body: `{"access_token":913579113,"token_type":"Bearer","expires_in":900}`,
			private: "913579113", want: []string{"access_token", "string", "cannot unmarshal"}},
		{name: "string lifetime", body: `{"access_token":"tok","token_type":"Bearer","expires_in":"synthetic-private-lifetime"}`,
			private: "synthetic-private-lifetime", want: []string{"expires_in", "int64", "cannot unmarshal"}},
		{name: "syntax error", body: `{"access_token":@}`, private: "@", want: []string{"byte offset"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			checkUnreadableMintResponseOmitsDecodeValues(t, c.body, c.private, c.want)
		})
	}
}

func checkUnreadableMintResponseOmitsDecodeValues(t *testing.T, body, private string, want []string) {
	t.Helper()
	client := mintAnswering(t, http.StatusOK, body)
	_, err := client.ListClusterTypesWithResponse(context.Background(), "us-texas-1", nil)
	if err == nil {
		t.Fatal("the read succeeded despite the unreadable mint response")
	}
	if strings.Contains(err.Error(), private) {
		t.Errorf("error contains the decode value %q:\n%s", private, err)
	}
	for _, raise := range mintErrorReporters(err) {
		var diags diag.Diagnostics
		raise(&diags)
		if len(diags) != 1 {
			t.Fatalf("%d diagnostics, want 1", len(diags))
		}
		detail := diags[0].Detail()
		for _, fragment := range want {
			if !strings.Contains(detail, fragment) {
				t.Errorf("detail doesn't name the decode problem %q:\n%s", fragment, detail)
			}
		}
		if strings.Contains(detail, private) {
			t.Errorf("detail contains the decode value %q:\n%s", private, detail)
		}
	}
}

func checkMintRefusal(t *testing.T, wantSummary, wantInDet, wantNotInDet string, diags diag.Diagnostics) {
	t.Helper()
	if len(diags) != 1 {
		t.Fatalf("%d diagnostics, want 1", len(diags))
	}
	if got := diags[0].Summary(); got != wantSummary {
		t.Errorf("summary %q, want %q", got, wantSummary)
	}
	detail := diags[0].Detail()
	if !strings.Contains(detail, wantInDet) {
		t.Errorf("detail doesn't carry the platform's answer %q:\n%s", wantInDet, detail)
	}
	if n := strings.Count(detail, "Request id: rid-mint"); n != 1 {
		t.Errorf("detail names the mint's request id %d times, want once:\n%s", n, detail)
	}
	if wantNotInDet != "" && strings.Contains(detail, wantNotInDet) {
		t.Errorf("detail blames the credential for a mint that wasn't refused:\n%s", detail)
	}
}

// The operation's own 401, after a good mint, is a refusal of that
// operation and keeps the ordinary diagnostic.
func TestAnOperationsOwn401IsNotBlamedOnTheMint(t *testing.T) {
	client := mintAnswering(t, http.StatusOK, goodMint)
	r, err := client.ListClusterTypesWithResponse(context.Background(), "us-texas-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	var diags diag.Diagnostics
	addAPIError(&diags, "create the cluster", r.HTTPResponse, r.Body, nil)
	if got := diags[0].Summary(); got != "Could not create the cluster" {
		t.Errorf("summary %q, want the ordinary one", got)
	}
	if !strings.Contains(diags[0].Detail(), "rid-op") {
		t.Errorf("detail doesn't name the operation's request id:\n%s", diags[0].Detail())
	}
}

// mintThrottled is a platform whose token endpoint always answers 429, with
// retryAfter as its Retry-After when it isn't empty, behind the provider's
// own retrying transport. It counts the token requests.
func mintThrottled(t *testing.T, retryAfter string) (*k0rdent.ClientWithResponses, *mintThrottleRequests) {
	t.Helper()
	var requests mintThrottleRequests
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/regions/global/auth/token", func(w http.ResponseWriter, r *http.Request) {
		requests.operationID.Store(r.Header.Get(k0rdent.ClientRequestIDHeader))
		requests.count.Add(1)
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Kong-Request-Id", "rid-mint")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = fmt.Fprint(w, `{"error":{"code":429,"message":"rate_limit_exceeded"}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	rt, _ := fastTransport(t)
	client, err := k0rdent.New(srv.URL,
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential("sa", "secret", nil)),
		k0rdent.WithTransport(rt))
	if err != nil {
		t.Fatal(err)
	}
	return client, &requests
}

type mintThrottleRequests struct {
	count       atomic.Int32
	operationID atomic.Value
}

// A 429 on the token request has to say how long the platform asked to wait,
// as the same 429 on any other request does. A Retry-After can accompany
// either the credential limit or the failed-verification limit for an address.
func TestA429OnTheTokenRequestNamesTheWaitAndTheNextStep(t *testing.T) {
	const (
		perCredential    = "10 access tokens a minute by default"
		sourceFailures   = "failed credential checks from one client address"
		checkCredentials = "Check for invalid or expired credentials"
		perBlock         = "Each provider block that calls the platform, aliases included, asks for its own token"
		ownCredential    = "give pipelines that run at the same time credentials of their own"
		honourWait       = "Wait as long as the platform asked, then run again."
		again            = "Run again in a minute."
		perAddress       = "it's the gateway's limit on requests from one client address"
		// The advice this replaced counted tokens per command, which a
		// configuration with more than one provider block exceeds.
		perCommand = "up to two"
	)
	cases := []struct {
		name, retryAfter string
		deadline         time.Duration
		wantMints        int32
		want, wantNot    []string
	}{
		{name: "a wait longer than the provider takes", retryAfter: "600", wantMints: 1,
			want: []string{"The platform asked for a wait of 10m0s, longer than the 5m0s left before this operation's deadline.",
				perCredential, perBlock, honourWait, ownCredential, sourceFailures, checkCredentials},
			wantNot: []string{perAddress, perCommand, again}},
		{name: "a wait longer than the deadline", retryAfter: "45", deadline: 10 * time.Second, wantMints: 1,
			want: []string{"The platform asked for a wait of 45s, longer than the 10s left before this operation's deadline.",
				perCredential, honourWait, sourceFailures},
			wantNot: []string{perAddress, perCommand, again}},
		{name: "every retry spent on waits the provider takes", retryAfter: "30", wantMints: 7,
			want:    []string{perCredential, perBlock, again, ownCredential, sourceFailures},
			wantNot: []string{"asked for a wait", perAddress, perCommand, honourWait}},
		{name: "the gateway's limit, which names no wait", wantMints: 7,
			want:    []string{perAddress},
			wantNot: []string{"asked for a wait", ownCredential, perCommand, sourceFailures}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client, requests := mintThrottled(t, c.retryAfter)
			ctx := context.Background()
			if c.deadline > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, c.deadline)
				defer cancel()
			}
			_, err := client.ListClusterTypesWithResponse(ctx, "us-texas-1", nil)
			if err == nil {
				t.Fatal("the read succeeded despite the token request failing")
			}
			id := requests.checkAttempts(t, c.wantMints)
			for _, raise := range mintErrorReporters(err) {
				var diags diag.Diagnostics
				raise(&diags)
				checkMintThrottle(t, c.want, c.wantNot, diags)
				assertCorrelationDetail(t, diags, id, "rid-mint", int(c.wantMints))
			}
		})
	}
}

func checkMintThrottle(t *testing.T, want, wantNot []string, diags diag.Diagnostics) {
	t.Helper()
	if len(diags) != 1 {
		t.Fatalf("%d diagnostics, want 1", len(diags))
	}
	const summary = "Could not create the cluster because the provider couldn't get an access token"
	if got := diags[0].Summary(); got != summary {
		t.Errorf("summary %q, want %q", got, summary)
	}
	detail := diags[0].Detail()
	for _, w := range append([]string{"429 Too Many Requests", "rate_limit_exceeded"}, want...) {
		if !strings.Contains(detail, w) {
			t.Errorf("detail doesn't say %q:\n%s", w, detail)
		}
	}
	for _, w := range wantNot {
		if strings.Contains(detail, w) {
			t.Errorf("detail says %q:\n%s", w, detail)
		}
	}
	if n := strings.Count(detail, "Request id: rid-mint"); n != 1 || !strings.HasSuffix(detail, "Request id: rid-mint") {
		t.Errorf("detail names the request id %d times, want once and last:\n%s", n, detail)
	}
}

func mintErrorReporters(err error) []func(*diag.Diagnostics) {
	return []func(*diag.Diagnostics){
		func(d *diag.Diagnostics) { addAPIError(d, "create the cluster", nil, nil, err) },
		func(d *diag.Diagnostics) { addWaitError(d, "Could not create the cluster", err) },
		func(d *diag.Diagnostics) { addAdvisedError(d, "Could not create the cluster", "Run it again.", err) },
	}
}

type credentialGateTestProvider struct{ fwprovider.Provider }

func (p credentialGateTestProvider) DataSources(context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{func() datasource.DataSource { return credentialGateTestDataSource{} }}
}

type credentialGateTestDataSource struct{}

func (credentialGateTestDataSource) Metadata(_ context.Context, _ datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = "k0rdent_credential_gate_probe"
}

func (credentialGateTestDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = dschema.Schema{Attributes: map[string]dschema.Attribute{
		"access_token": dschema.StringAttribute{Computed: true},
	}}
}

func (credentialGateTestDataSource) Read(context.Context, datasource.ReadRequest, *datasource.ReadResponse) {
}

func TestCredentialGateInspectsRegisteredDataSource(t *testing.T) {
	probe := credentialGateTestProvider{Provider: New("credential-gate-test")()}
	findings, _ := schemaCredentialFindings(context.Background(), probe)
	for _, finding := range findings {
		if strings.Contains(finding, "data source k0rdent_credential_gate_probe") && strings.Contains(finding, "access_token") {
			return
		}
	}
	t.Errorf("findings = %q, want the registered data source's access_token", findings)
}

func (r *mintThrottleRequests) checkAttempts(t *testing.T, want int32) string {
	t.Helper()
	if got := r.count.Load(); got != want {
		t.Errorf("%d token requests, want %d", got, want)
	}
	id, ok := r.operationID.Load().(string)
	if !ok || id == "" {
		t.Error("missing token request operation ID")
	}
	return id
}

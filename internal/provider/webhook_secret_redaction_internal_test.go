package provider

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

type webhookRedactionCase struct {
	name         string
	serve        http.HandlerFunc
	shows, fixed string
	summary      string
	run          func(*testing.T, *webhookSubscriptionResource, tfsdk.Config) diag.Diagnostics
	// numbered sends through the retry layer, whose errors carry an operation id.
	numbered bool
}

const webhookTestSecret = "fixture-webhook-secret-0123456789"

// An answer that quotes the signing secret it was sent mustn't print it:
// `secret_wo` is write-only so that it reaches no log. A refusal is still
// shown, secret hidden. A 2xx body is never shown.
func TestAWebhookRefusalHidesTheSecretItWasSent(t *testing.T) {
	quoted := "secret " + webhookTestSecret + " rejected"

	for _, c := range []webhookRedactionCase{
		{name: "a refused create", serve: refuseWebhook(quoted), shows: "secret [REDACTED] rejected",
			fixed: "The platform answered ", summary: "Could not create the webhook subscription", run: runWebhookCreate},
		{name: "a create accepted unreadably", serve: acceptWebhookUnreadably(t, quoted), shows: "Request id: secret [REDACTED] rejected",
			fixed: "The body isn't shown", summary: "Unexpected response when asked to create the webhook subscription", run: runWebhookCreate},
		{name: "a refused rotation", serve: refuseWebhook(quoted), shows: "secret [REDACTED] rejected",
			fixed: "The platform answered ", summary: "Could not rotate the webhook subscription's secret", run: runWebhookRotation},
		{name: "a rotation answering for another subscription", serve: mismatchWebhookIdentity(quoted),
			shows: "Request id: secret [REDACTED] rejected", fixed: "The platform returned a reply for a different subscription.",
			summary: "Could not rotate the webhook subscription's secret", run: runWebhookRotation},
	} {
		t.Run(c.name, func(t *testing.T) {
			runWebhookRedactionCase(t, c, webhookTestSecret)
		})
	}
}

func TestAWebhookRefusalHidesASecretSplitAcrossDiagnosticParts(t *testing.T) {
	for _, tc := range []struct {
		name, secret, message, reason, requestID string
	}{
		{name: "message and reason", secret: "AAAA11111111\n\nReason: BBBB22222222",
			message: "x AAAA11111111", reason: "BBBB22222222"},
		{name: "message and request id", secret: "AAAA11111111\n\nRequest id: BBBB22222222",
			message: "x AAAA11111111", requestID: "BBBB22222222"},
	} {
		for _, numbered := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, operation id %t", tc.name, numbered), func(t *testing.T) {
				c := webhookRedactionCase{
					numbered: numbered,
					serve: func(w http.ResponseWriter, _ *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusUnprocessableEntity)
						writeJSON(w, map[string]any{"error": map[string]any{
							"code": 422, "message": tc.message, "reason": tc.reason, "requestId": tc.requestID,
						}})
					},
					shows: "x [REDACTED]", fixed: "The platform answered ",
					summary: "Could not create the webhook subscription", run: runWebhookCreate,
				}
				runWebhookRedactionCase(t, c, tc.secret)
			})
		}
	}
}

func TestWholeWebhookDiagnosticHidesTheSecret(t *testing.T) {
	repeated := &k0rdent.APIError{StatusCode: http.StatusUnprocessableEntity, Status: "422 Unprocessable Entity", Message: webhookTestSecret}
	for _, tc := range []struct {
		name, secret, wantSummary, wantDetail string
		resp                                  *http.Response
		body                                  []byte
		err                                   error
	}{
		{name: "header-derived advice", wantDetail: `Project "[REDACTED]" is locked`,
			resp: &http.Response{StatusCode: http.StatusUnprocessableEntity, Status: "422 Unprocessable Entity", Header: http.Header{
				mismatchProjectHeader: {webhookTestSecret}, mismatchAskedHeader: {"west"},
			}}, body: []byte(`{"error":{"code":422,"message":"wrong region","reason":"PROJECT_REGION_MISMATCH"}}`)},
		{name: "trailing carriage return", secret: webhookTestSecret + "\r", wantDetail: "secret [REDACTED] rejected"},
		{name: "inner zero-width space", secret: webhookTestSecret[:16] + "\u200b" + webhookTestSecret[16:],
			wantDetail: "secret [REDACTED] rejected"},
		{name: "leading byte order mark", secret: "\ufeff" + webhookTestSecret, wantDetail: "secret [REDACTED] rejected"},
		{name: "two copies of response text", wantDetail: "repeated: 422 Unprocessable Entity: [REDACTED]",
			err: fmt.Errorf("create: %w; repeated: %v", repeated, repeated)},
		{name: "status zero transport error", wantDetail: "The request did not complete: create: 0: [REDACTED]",
			err: fmt.Errorf("create: %w", &k0rdent.APIError{Message: webhookTestSecret})},
		{name: "secret in URL and summary", wantSummary: "Could not create [REDACTED] using [REDACTED]",
			wantDetail: "https://hooks.example.test/[REDACTED]",
			err:        &url.Error{Op: "Post", URL: "https://hooks.example.test/" + webhookTestSecret, Err: errors.New("connection refused")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var diags diag.Diagnostics
			secret := webhookTestSecret
			resp, body := tc.resp, tc.body
			if tc.secret != "" {
				secret = tc.secret
				resp = &http.Response{StatusCode: http.StatusUnprocessableEntity, Status: "422 Unprocessable Entity",
					Header: http.Header{"Content-Type": {"application/json"}}}
				body = []byte(fmt.Sprintf(`{"error":{"code":422,"message":%q}}`, "secret "+secret+" rejected"))
			}
			what := apiCall("test the webhook")
			if tc.wantSummary != "" {
				what = apiCall("create " + webhookTestSecret + " using " + webhookTestSecret)
			}
			addDiagnosticsHiding(&diags, secret, apiErrorDiagnostics(what, resp, body, tc.err))
			assertWholeDiagnosticRedaction(t, diags, secret, tc.wantSummary, tc.wantDetail)
		})
	}
}

func TestEveryWebhookErrorPathHidesControlBearingSecrets(t *testing.T) {
	secrets := []string{
		webhookTestSecret + "\r",
		webhookTestSecret[:16] + "\u200b" + webhookTestSecret[16:],
		"\ufeff" + webhookTestSecret,
	}
	for _, path := range []string{"response error", "transport error", "oversized body", "mint error"} {
		for _, secret := range secrets {
			t.Run(fmt.Sprintf("%s/%q", path, secret), func(t *testing.T) {
				message := "secret " + secret + " rejected"
				var resp *http.Response
				var body []byte
				var err error
				switch path {
				case "response error":
					resp = &http.Response{StatusCode: http.StatusUnprocessableEntity, Status: "422 Unprocessable Entity",
						Header: http.Header{"Content-Type": {"application/json"}}}
					body = []byte(fmt.Sprintf(`{"error":{"code":422,"message":%q}}`, message))
				case "transport error":
					err = errors.New(message)
				case "oversized body":
					err = fmt.Errorf("download: %s: %w", message, behavior.ErrResponseBodyLimit)
				case "mint error":
					err = fmt.Errorf("token: %s: %w", message, k0rdent.ErrTokenMint)
				}
				var diags diag.Diagnostics
				addDiagnosticsHiding(&diags, secret, apiErrorDiagnostics("test the webhook", resp, body, err))
				assertWholeDiagnosticRedaction(t, diags, secret, "", "[REDACTED]")
			})
		}
	}
}

type diagnosticErrorHelperCase struct {
	name       string
	calls      []string
	wantOutput bool
}

func TestDiagnosticErrorHelpersDoNotEscapeBeforeRedaction(t *testing.T) {
	outputCalls := 0
	for _, file := range []string{"apierr.go", "apierr_detail.go", "apierr_quota.go", "apierr_request_ids.go", "apierr_wait.go", "token_mint_error.go"} {
		for _, tc := range diagnosticErrorHelperCases(t, file) {
			t.Run(tc.name, func(t *testing.T) {
				outputCalls += checkDiagnosticErrorHelperCase(t, tc)
			})
		}
	}
	if outputCalls == 0 {
		t.Error("addDiagnosticHiding does not escape the redacted diagnostic")
	}
}

func diagnosticErrorHelperCases(t *testing.T, filename string) []diagnosticErrorHelperCase {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), filename, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var cases []diagnosticErrorHelperCase
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		cases = append(cases, diagnosticErrorHelperCase{
			name: fn.Name.Name, calls: diagnosticErrorHelperCalls(fn), wantOutput: fn.Name.Name == "addDiagnosticHiding",
		})
	}
	return cases
}

func diagnosticErrorHelperCalls(fn *ast.FuncDecl) []string {
	var calls []string
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		name, ok := call.Fun.(*ast.Ident)
		if !ok {
			return true
		}
		switch name.Name {
		case "escapeControl", "redactDiagnosticText":
			calls = append(calls, name.Name)
		}
		return true
	})
	return calls
}

func checkDiagnosticErrorHelperCase(t *testing.T, tc diagnosticErrorHelperCase) int {
	t.Helper()
	outputCalls := 0
	for _, call := range tc.calls {
		if !tc.wantOutput {
			t.Errorf("%s calls %s before the diagnostic output point", tc.name, call)
			continue
		}
		outputCalls++
	}
	return outputCalls
}

func TestWebhookSecretLengthValidationProtectsWholeDiagnosticReplacement(t *testing.T) {
	r := &webhookSubscriptionResource{}
	var got resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &got)
	attribute, ok := got.Schema.Attributes["secret_wo"].(schema.StringAttribute)
	if !ok {
		t.Fatal("secret_wo is not a string attribute")
	}
	for _, tc := range []struct {
		name, value string
		wantError   bool
	}{
		{name: "below minimum", value: strings.Repeat("s", k0rdent.CreateWebhookSubscriptionJSONBodySecretMinLength-1), wantError: true},
		{name: "minimum", value: strings.Repeat("s", k0rdent.CreateWebhookSubscriptionJSONBodySecretMinLength)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var validated validator.StringResponse
			for _, v := range attribute.Validators {
				v.ValidateString(context.Background(), validator.StringRequest{
					Path: path.Root("secret_wo"), ConfigValue: types.StringValue(tc.value),
				}, &validated)
			}
			if validated.Diagnostics.HasError() != tc.wantError {
				t.Errorf("validation errors = %v, want error %t", validated.Diagnostics.Errors(), tc.wantError)
			}
		})
	}
}

func assertWholeDiagnosticRedaction(t *testing.T, diags diag.Diagnostics, secret, wantSummary, wantDetail string) {
	t.Helper()
	if len(diags) != 1 || !diags.HasError() {
		t.Fatalf("diagnostics = %q, want one error", diagText(diags))
	}
	got := diags[0]
	if strings.Contains(got.Summary(), secret) || strings.Contains(got.Detail(), secret) {
		t.Errorf("diagnostic prints the secret: %q / %q", got.Summary(), got.Detail())
	}
	if wantSummary != "" && got.Summary() != wantSummary {
		t.Errorf("summary = %q, want %q", got.Summary(), wantSummary)
	}
	if !strings.Contains(got.Detail(), wantDetail) {
		t.Errorf("detail = %q, want it to contain %q", got.Detail(), wantDetail)
	}
}

func TestTransportErrorRedactionPreservesProviderWording(t *testing.T) {
	for _, tc := range []struct {
		name, wantDetail string
		err              error
	}{
		{name: "oversized conflict", err: readOversizedKubeconfig(t, http.StatusConflict, testTransport(t)),
			wantDetail: "The response body exceeded the size limit: getClusterKubeconfig: 409 Conflict\n" +
				"response body exceeds 1048576 byte limit: response body limit exceeded"},
		{name: "request operation", err: k0rdent.NewRequestError("getCluster", errors.New("connection refused")),
			wantDetail: "The request did not complete: getCluster: connection refused"},
		{name: "API response within operation", err: fmt.Errorf("getCluster: %w", &k0rdent.APIError{
			StatusCode: http.StatusConflict, Status: "409 Conflict", Message: webhookTestSecret,
		}), wantDetail: "The request did not complete: getCluster: 409 Conflict: [REDACTED]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var diags diag.Diagnostics
			addDiagnosticsHiding(&diags, webhookTestSecret, apiErrorDiagnostics("test the transport", nil, nil, tc.err))
			if len(diags) != 1 || !diags.HasError() {
				t.Fatalf("transport diagnostics = %q, want one error", diagText(diags))
			}
			got := diags[0]
			if got.Summary() != "Could not test the transport" || got.Detail() != tc.wantDetail {
				t.Fatalf("transport diagnostic = %q / %q, want %q / %q",
					got.Summary(), got.Detail(), "Could not test the transport", tc.wantDetail)
			}
		})
	}
}

func writeHeldSubscription(w http.ResponseWriter) {
	writeJSON(w, map[string]any{"subscriptions": []any{map[string]any{"id": testSubscriptionID, "url": "https://hooks.example.test/x", "event_types": []string{}, "secret_version": 1}}})
}

func mismatchWebhookIdentity(requestID string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet {
			writeHeldSubscription(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", requestID)
		writeJSON(w, map[string]any{"id": "11111111-1111-1111-1111-111111111111", "secret_version": 2})
	}
}

func refuseWebhook(quoted string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		writeJSON(w, map[string]any{"error": map[string]any{"code": 422, "message": quoted}})
	}
}

// acceptWebhookUnreadably takes the create with a body the client can't
// decode, and lists no subscription, so the create can't be recorded.
func acceptWebhookUnreadably(t *testing.T, quoted string) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, map[string]any{"subscriptions": []any{}})
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("X-Request-Id", quoted)
		w.WriteHeader(http.StatusCreated)
		if _, err := w.Write([]byte(quoted)); err != nil {
			t.Error(err)
		}
	}
}

func runWebhookRedactionCase(t *testing.T, c webhookRedactionCase, secret string) {
	t.Helper()
	freshProviderDiagnosticSecrets(t)
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			writes.Add(1)
		case http.MethodGet:
			if strings.Contains(c.summary, "rotate") {
				writeHeldSubscription(w)
				return
			}
			writeJSON(w, map[string]any{"subscriptions": []any{}})
			return
		}
		c.serve(w, r)
	}))
	defer server.Close()
	meta := testDirectMeta(t, server.URL, time.Minute)
	if c.numbered {
		meta = testClusterMeta(t, server.URL, time.Minute)
	}
	r := withMeta(&webhookSubscriptionResource{}, meta)
	raw, s := testValue(t, r, map[string]tftypes.Value{
		"url": str("https://hooks.example.test/x"), "secret_wo_version": num(2), "secret_wo": str(secret),
	})
	diags := c.run(t, r, tfsdk.Config{Raw: raw, Schema: s.Schema})
	assertWebhookRedaction(t, c, secret, writes.Load(), diags)
	if got := k0rdent.RedactDiagnosticText(secret); got != "[REDACTED]" {
		t.Errorf("secret after the direct resource call redacted to %q, want [REDACTED]", got)
	}
}

func assertWebhookRedaction(t *testing.T, c webhookRedactionCase, secret string, writes int32, diags diag.Diagnostics) {
	t.Helper()
	text := diagText(diags)
	switch {
	case writes == 0:
		t.Fatal("nothing was sent")
	case !diags.HasError():
		t.Fatalf("no error:\n%s", text)
	case diags.Errors()[0].Summary() != c.summary:
		t.Errorf("summary = %q, want %q", diags.Errors()[0].Summary(), c.summary)
	case !strings.Contains(text, c.fixed):
		t.Errorf("the diagnostic changed provider wording %q:\n%s", c.fixed, text)
	case strings.Contains(text, secret):
		t.Errorf("the diagnostic prints the secret:\n%s", text)
	case !strings.Contains(text, c.shows):
		t.Errorf("the diagnostic doesn't say %q:\n%s", c.shows, text)
	}
}

func TestWebhookUpdateRegistersSecretWithoutRotation(t *testing.T) {
	freshProviderDiagnosticSecrets(t)
	const secret = "webhook-update-without-rotation-0123456789"
	server := httptest.NewServer(refuseWebhook("secret " + secret + " rejected"))
	t.Cleanup(server.Close)
	r := withMeta(&webhookSubscriptionResource{}, testClusterMeta(t, server.URL, time.Minute))
	raw, s := testValue(t, r, map[string]tftypes.Value{
		"url": str("https://hooks.example.test/x"), "secret_wo_version": num(1), "secret_wo": str(secret),
	})
	diags := runWebhookUpdateVersion(t, r, tfsdk.Config{Raw: raw, Schema: s.Schema}, 1)
	text := diagText(diags)
	if !diags.HasError() || strings.Contains(text, secret) || !strings.Contains(text, "[REDACTED]") {
		t.Fatalf("update diagnostics = %q, want an error that hides the secret", text)
	}
}

func TestWebhookModifyPlanRegistersSecret(t *testing.T) {
	freshProviderDiagnosticSecrets(t)
	const secret = "webhook-modify-plan-registration-0123456789"
	r := &webhookSubscriptionResource{}
	raw, s := testValue(t, r, map[string]tftypes.Value{
		"url": str("https://hooks.example.test/x"), "secret_wo_version": num(1), "secret_wo": str(secret),
	})
	state := tftypes.NewValue(s.Schema.Type().TerraformType(context.Background()), nil)
	resp := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Raw: raw, Schema: s.Schema}}
	r.ModifyPlan(context.Background(), resource.ModifyPlanRequest{
		Config: tfsdk.Config{Raw: raw, Schema: s.Schema}, Plan: tfsdk.Plan{Raw: raw, Schema: s.Schema},
		State: tfsdk.State{Raw: state, Schema: s.Schema},
	}, &resp)
	if got := k0rdent.RedactDiagnosticText(secret); got != "[REDACTED]" {
		t.Fatalf("secret after ModifyPlan redacted to %q, want [REDACTED]", got)
	}
}

func runWebhookRotation(t *testing.T, r *webhookSubscriptionResource, config tfsdk.Config) diag.Diagnostics {
	return runWebhookUpdateVersion(t, r, config, 2)
}

func runWebhookUpdateVersion(t *testing.T, r *webhookSubscriptionResource, config tfsdk.Config, version int64) diag.Diagnostics {
	unknown := func(typ tftypes.Type) tftypes.Value { return tftypes.NewValue(typ, tftypes.UnknownValue) }
	prior, _ := testValue(t, r, map[string]tftypes.Value{
		"id": str(testSubscriptionID), "url": str("https://hooks.example.test/x"),
		"secret_wo_version": num(1), "rotation_overlap": tftypes.NewValue(tftypes.Bool, true),
		"secret_version": num(1), "is_active": tftypes.NewValue(tftypes.Bool, true),
		"created_at": str("2026-10-10T00:00:00Z"),
	})
	planned, _ := testValue(t, r, map[string]tftypes.Value{
		"id": str(testSubscriptionID), "url": str("https://hooks.example.test/x"),
		"secret_wo_version": num(version), "rotation_overlap": tftypes.NewValue(tftypes.Bool, true),
		"secret_version": unknown(tftypes.Number), "is_active": unknown(tftypes.Bool),
		"rotated_at": unknown(tftypes.String), "previous_secret_expires_at": unknown(tftypes.String),
		"created_at": str("2026-10-10T00:00:00Z"),
	})
	resp := resource.UpdateResponse{State: tfsdk.State{Raw: prior, Schema: config.Schema}}
	r.Update(context.Background(), resource.UpdateRequest{
		State:  tfsdk.State{Raw: prior, Schema: config.Schema},
		Plan:   tfsdk.Plan{Raw: planned, Schema: config.Schema},
		Config: config,
	}, &resp)
	return resp.Diagnostics
}

func runWebhookCreate(t *testing.T, r *webhookSubscriptionResource, config tfsdk.Config) diag.Diagnostics {
	unknown := func(typ tftypes.Type) tftypes.Value { return tftypes.NewValue(typ, tftypes.UnknownValue) }
	planned, _ := testValue(t, r, map[string]tftypes.Value{
		"id": unknown(tftypes.String), "url": str("https://hooks.example.test/x"),
		"secret_wo_version": num(2), "rotation_overlap": tftypes.NewValue(tftypes.Bool, true),
		"secret_version": unknown(tftypes.Number), "is_active": unknown(tftypes.Bool),
		"created_at": unknown(tftypes.String), "rotated_at": unknown(tftypes.String),
		"previous_secret_expires_at": unknown(tftypes.String),
	})
	empty, _ := testValue(t, r, nil)
	resp := resource.CreateResponse{State: tfsdk.State{Raw: empty, Schema: config.Schema}}
	r.Create(context.Background(), resource.CreateRequest{
		Plan:   tfsdk.Plan{Raw: planned, Schema: config.Schema},
		Config: config,
	}, &resp)
	return resp.Diagnostics
}

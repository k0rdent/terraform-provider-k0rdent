package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/hashicorp/terraform-plugin-framework/action"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// hostile carries what a terminal acts on rather than prints: a bare ESC, an
// OSC title rewrite ended by BEL, a CSI colour, DEL and the one-byte C1 CSI.
// encoding/json decodes `\u001b` in a body to the raw byte, so a platform
// answer can put any of these in a field the provider quotes.
const hostile = "a\x1bb \x1b]0;x\x07 \x1b[31mred \x7f \u009b2J\rz"

// assertNoControlRunes fails for any control character a diagnostic would
// hand to a terminal. Newline and tab are layout, and stay.
func assertNoControlRunes(t *testing.T, diags diag.Diagnostics) {
	t.Helper()
	if len(diags) == 0 {
		t.Fatal("no diagnostic was added")
	}
	for _, d := range diags {
		for field, text := range map[string]string{"summary": d.Summary(), "detail": d.Detail()} {
			for _, r := range text {
				if unicode.IsControl(r) && r != '\n' && r != '\t' {
					t.Errorf("%s carries control character %U:\n%q", field, r, text)
					break
				}
			}
		}
		// The text is shown escaped, not dropped, so it can still be quoted
		// in a support ticket.
		if !strings.Contains(d.Detail(), `\x1b`) {
			t.Errorf("detail does not show the escape visibly:\n%q", d.Detail())
		}
	}
}

func hostileResponse(t *testing.T, status int, body any) (*http.Response, []byte) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	resp := &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, hostile),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}
	return resp, raw
}

func TestPlatformTextInAnAPIErrorIsEscaped(t *testing.T) {
	t.Parallel()
	resp, body := hostileResponse(t, http.StatusUnprocessableEntity, map[string]any{"error": map[string]any{
		"code": 422, "message": hostile, "reason": hostile, "requestId": hostile,
		"details": []any{map[string]any{
			"reason": "QUOTA_EXCEEDED",
			"metadata": map[string]any{
				"dimension": hostile, "requested": 2, "admissible": 1, "bindingScope": hostile,
				"scopes": []any{map[string]any{"scope": hostile, "targetId": hostile, "limit": 1, "used": 1}},
			},
		}},
	}})
	var diags diag.Diagnostics
	addAPIError(&diags, "create the cluster", resp, body, nil)
	assertNoControlRunes(t, diags)
}

// A 2xx the caller did not expect is quoted by its status line and content
// type, and the body never.
func TestAnUnreadableAnswerIsEscaped(t *testing.T) {
	t.Parallel()
	resp := &http.Response{StatusCode: http.StatusOK, Status: "200 " + hostile,
		Header: http.Header{"Content-Type": []string{hostile}}}
	var diags diag.Diagnostics
	addAPIError(&diags, "create the cluster", resp, []byte(hostile), nil)
	assertNoControlRunes(t, diags)
}

func TestATransportErrorIsEscaped(t *testing.T) {
	t.Parallel()
	var diags diag.Diagnostics
	addAPIError(&diags, "create the cluster", nil, nil, errors.New(hostile))
	assertNoControlRunes(t, diags)
}

func TestPoolAndFingerprintReadErrorsAreEscaped(t *testing.T) {
	client, err := k0rdent.NewClientWithResponses("http://test.invalid", k0rdent.WithHTTPClient(doerFunc(
		func(*http.Request) (*http.Response, error) { return nil, errors.New(hostile) })))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("instance group pools", func(t *testing.T) {
		pools := func(ids ...string) types.Map {
			entries := map[string]instanceGroupPoolModel{}
			for _, id := range ids {
				entries[id] = instanceGroupPoolModel{Size: types.Int64Value(1)}
			}
			value, diags := types.MapValueFrom(context.Background(), instanceGroupPoolObjectType(), entries)
			if diags.HasError() {
				t.Fatal(diags)
			}
			return value
		}
		r := withMeta(&instanceGroupResource{}, &Meta{Client: client})
		diags := r.scaleUp(context.Background(), clusterTarget{region: "test", project: "test"}, deleteIdentity{id: "g1", uid: heldUpdateUID},
			instanceGroupModel{NodePool: pools("workers", "added")}, instanceGroupModel{NodePool: pools("workers")})
		assertNoControlRunes(t, diags)
	})

	t.Run("SSH fingerprints", func(t *testing.T) {
		diags := holdPlatformFingerprints(context.Background(), &Meta{Client: client}, memPrivate{}, opsWithRefs(t, credA), true)
		assertNoControlRunes(t, diags)
	})
}

// A cluster's `stateMessage` reaches the console through a wait's error.
func TestAClusterStateMessageIsEscaped(t *testing.T) {
	t.Parallel()
	message := hostile
	failed := k0rdent.ClusterStateFailed
	err := fmt.Errorf("the cluster is failed%s", clusterStates.detail(k0rdent.Cluster{State: &failed, StateMessage: &message}))
	var diags diag.Diagnostics
	addWaitError(&diags, "Could not create the cluster", err)
	assertNoControlRunes(t, diags)
}

func TestKubeconfigDownloadIgnoresEarlierIssuanceFailures(t *testing.T) {
	t.Parallel()
	p := &kubeconfigPlatform{withheld: 1 << 30, clusterState: "active", issueFailed: true,
		failureReason: hostile, window: 50 * time.Millisecond}
	_, diags := openTestKubeconfig(t, p, time.Hour)
	if p.metadataRequests.Load() != 0 || !diags.HasError() {
		t.Fatal("expected a download error without reading issuance records")
	}
	detail := detailOf(diags)
	if !strings.Contains(detail, "has not issued it a kubeconfig") || strings.ContainsAny(detail, "\x1b\x07") || strings.Contains(detail, `\x1b`) {
		t.Fatalf("expected only the current download failure, got %q", detail)
	}
}

func TestKubeconfigDiagnosticEscapesReportedDetail(t *testing.T) {
	t.Parallel()
	var diags diag.Diagnostics
	addKubeconfigError(&diags, "Download failed", kubeconfigFailure{summary: "Download failed", detail: hostile})
	assertNoControlRunes(t, diags)
}

func TestAFailedClusterStateMessageOnAKubeconfigIsEscaped(t *testing.T) {
	t.Parallel()
	p := &kubeconfigPlatform{withheld: 1 << 30, clusterState: "failed", stateMessage: hostile,
		window: 50 * time.Millisecond}
	_, diags := openTestKubeconfig(t, p, time.Hour)
	assertNoControlRunes(t, diags)
}

// Escaping runs after redaction, so a secret is still found and replaced, and
// a credential that itself carries a control character is not split by it.
func TestEscapingKeepsRedaction(t *testing.T) {
	t.Setenv(EnvVar(envClientSecret), "s3cret\x1btail")
	got := redactDiagnosticText("echoed s3cret\x1btail and Bearer abcdefghijklmnop\x07")
	if strings.Contains(got, "s3cret") || strings.Contains(got, "abcdefghijklmnop") {
		t.Errorf("a credential survived: %q", got)
	}
	want := `echoed [REDACTED] and Bearer [REDACTED]\a`
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A destroy warning quotes the addresses a grant resolved to and the store's
// ID, both written by the platform.
func TestADestroyWarningIsEscaped(t *testing.T) {
	t.Parallel()
	report := grantReport{"ig-a": {
		state:     string(k0rdent.FileStoreConsumerStatusStateActive),
		addresses: []string{"10.0.0.1", hostile},
	}}
	assertNoControlRunes(t, report.destroyWarning("fs-"+hostile))
}

// A line or paragraph separator starts a new line in some terminals and
// editors, and a bidi override reorders what follows it, so a message could
// pass for another line or show text other than it holds. Neither is a
// control character, so each is escaped by its class: Zl, Zp and Cf.
func TestSeparatorsAndFormatCharactersAreEscaped(t *testing.T) {
	const text = "a\u2028b\u2029c\u202edcba\u2066d\u200be\nf\tg"
	for name, got := range map[string]string{"escapeControl": escapeControl(text), "oneLine": oneLine(text)} {
		for _, r := range got {
			if unicode.In(r, unicode.Zl, unicode.Zp, unicode.Cf) {
				t.Errorf("%s left %U in %q", name, r, got)
			}
		}
		for _, want := range []string{"\\u2028", "\\u2029", "\\u202e", "\\u2066", "\\u200b"} {
			if !strings.Contains(got, want) {
				t.Errorf("%s doesn't show %s: %q", name, want, got)
			}
		}
	}
	if got := escapeControl(text); !strings.Contains(got, "e\nf\tg") {
		t.Errorf("escapeControl lost its layout: %q", got)
	}
	if got := oneLine(text); strings.ContainsAny(got, "\n\t") {
		t.Errorf("oneLine kept a newline or tab: %q", got)
	}
}

// A 2xx the caller couldn't read is reported by its status and content type,
// never its body. A successful answer is where a platform puts what it shows
// once, a signing secret for one, and a diagnostic reaches the console,
// TF_LOG and a CI log.
func TestASuccessfulAnswerIsNeverQuoted(t *testing.T) {
	t.Parallel()
	resp := &http.Response{StatusCode: http.StatusOK, Status: "200 OK",
		Header: http.Header{"Content-Type": []string{"text/plain"}}}
	var diags diag.Diagnostics
	addAPIError(&diags, "create the webhook subscription", resp,
		[]byte(`{"id":"x","signing_secret":"whsec_leaked_value"}`), nil)
	if !diags.HasError() {
		t.Fatal("an unreadable 2xx reported no error")
	}
	detail := diags.Errors()[0].Detail()
	if strings.Contains(detail, "whsec_leaked_value") || strings.Contains(detail, "signing_secret") {
		t.Errorf("the diagnostic quotes the body: %q", detail)
	}
	if !strings.Contains(detail, "200") || !strings.Contains(detail, "text/plain") {
		t.Errorf("the diagnostic doesn't name the status and content type: %q", detail)
	}
}

func TestSDKDecodeDiagnosticsOmitSuccessfulResponseValues(t *testing.T) {
	type credential struct {
		ExpiresAt time.Time `json:"expires_at"`
	}
	const private = "fixture-private-credential-value"
	result, err := behavior.Receive[credential](t.Context(), behavior.RetryPolicy{}, http.MethodGet, "readCredential",
		http.StatusOK, func(context.Context) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"credential-request"}},
				Body:       io.NopCloser(strings.NewReader(`{"expires_at":"` + private + `"}`)),
			}, nil
		})
	if result.Decoded() || err == nil {
		t.Fatal("the credential response decoded")
	}

	const what apiCall = "read the credential"
	var typed, bridged diag.Diagnostics
	addTypedAPIError(&typed, what, err)
	_, response, body, cause := sdkResult(result, err)
	addAPIError(&bridged, what, response, body, cause)
	for _, tc := range []struct {
		diags         diag.Diagnostics
		summary, text string
	}{
		{typed, "Could not read the credential", "response JSON could not be decoded"},
		{bridged, "Unexpected response when asked to read the credential", "The body isn't shown"},
	} {
		problems := tc.diags.Errors()
		if len(problems) != 1 || problems[0].Summary() != tc.summary {
			t.Errorf("expected diagnostic summary %q", tc.summary)
			continue
		}
		detail := problems[0].Detail()
		if !strings.Contains(detail, tc.text) || !strings.Contains(detail, "200 OK") ||
			!strings.Contains(detail, "credential-request") || strings.Contains(detail, private) ||
			strings.Contains(detail, "expires_at") || strings.Contains(detail, "cannot parse") {
			t.Errorf("diagnostic %q lost safe context or exposed parser data", tc.summary)
		}
	}
}

// Text the platform writes, a display name, a tag key, a kubeconfig's CA
// path, reaches the terminal through these builders, so an escape sequence in
// it has to arrive escaped.
func TestPlatformTextReachesWarningsEscaped(t *testing.T) {
	const esc = "\x1b]0;pwn\x07\x7f\u0085"
	tags, _ := types.MapValueFrom(context.Background(), types.StringType, map[string]string{"k" + esc: "v"})
	kubeconfig := "apiVersion: v1\nkind: Config\ncurrent-context: c\ncontexts:\n- name: c\n  context: {cluster: x, user: u}\n" +
		"clusters:\n- name: x\n  cluster: {server: \"https://h\", certificate-authority: \"/x\\e]0;pwn\\a\"}\n" +
		"users:\n- name: u\n  user: {token: t}\n"
	_, warnings, _ := parseKubeconfigDetails(kubeconfig, false)
	for name, text := range map[string]string{
		"list display name":          displayName(ptr("a"+esc+"b"), "c1"),
		"describeTags key":           describeTags(tags),
		"kubeconfig CA file warning": strings.Join(warnings, "\n"),
	} {
		unexpectedControl := func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }
		if text == "" || strings.ContainsFunc(text, unexpectedControl) {
			t.Errorf("%s: %q", name, text)
		}
	}
}

// The region list is platform text too, and the no-region error names its
// ids.
func TestTheNoRegionErrorEscapesTheRegionList(t *testing.T) {
	api := &regionsAPI{regions: []map[string]any{region("r1\x1b]0;pwn\x07", true), region("r2\nWarning: x", true)}}
	resp := planProject(t, regionsMeta(t, api, ""), nil, nil)
	if !resp.Diagnostics.HasError() {
		t.Fatal("a project with no region planned")
	}
	if d := resp.Diagnostics.Errors()[0].Detail(); !strings.Contains(d, "r1") || strings.ContainsAny(d, "\x1b\x07\n") {
		t.Errorf("detail = %q", d)
	}
}

// A list result's name is one line, and its id half is platform text too.
func TestAListResultNameStaysOneEscapedLine(t *testing.T) {
	for _, c := range []struct {
		display *string
		id      string
	}{
		{ptr("web\nWarning: fake"), "c1"},
		{ptr("a\tb"), "c1"},
		{ptr("a\x7f\u0085b"), "c1"},
		{nil, "c\n1"},
		{ptr("ok"), "c\x1b]0;pwn\x07"},
	} {
		if got := displayName(c.display, c.id); strings.ContainsFunc(got, unicode.IsControl) {
			t.Errorf("displayName(%v, %q) = %q", deref(c.display), c.id, got)
		}
	}
}

func diagnosticProtocolWrapper(s tfprotov6.ProviderServer) tfprotov6.ProviderServer {
	return WrapProtocolServer(s)
}

func freshProviderDiagnosticSecrets(t *testing.T) {
	t.Helper()
	k0rdent.ResetDiagnosticSecrets()
	t.Cleanup(k0rdent.ResetDiagnosticSecrets)
}

// The provider declares no state store, so Terraform never sends a state store
// RPC and the diagnostic boundary has none to wrap. A provider that gains one
// fails here until the boundary wraps tfprotov6.StateStoreServer again.
func TestTheProviderDeclaresNoStateStore(t *testing.T) {
	server := providerserver.NewProtocol6(New("test")())()
	schema, err := server.GetProviderSchema(context.Background(), &tfprotov6.GetProviderSchemaRequest{})
	if err != nil || len(schema.StateStoreSchemas) > 0 {
		t.Fatalf("the provider declares state stores %v (%v): the boundary must wrap tfprotov6.StateStoreServer", schema.StateStoreSchemas, err)
	}
}

func TestProtocolBoundaryOverridesEveryDiagnosticRPC(t *testing.T) {
	frameworkServer := providerserver.NewProtocol6(New("test")())()
	server := diagnosticProtocolWrapper(frameworkServer)
	if _, ok := server.(*redactingProtocolServer); !ok {
		t.Fatalf("the protocol factory installed %T, want the diagnostic boundary", server)
	}
	interfaces := []reflect.Type{
		reflect.TypeFor[tfprotov6.ProviderServer](),
		reflect.TypeFor[tfprotov6.ListResourceServer](),
		reflect.TypeFor[tfprotov6.ActionServer](),
	}
	rpcs := map[string]reflect.Method{}
	for _, iface := range interfaces {
		if !reflect.TypeOf(frameworkServer).Implements(iface) {
			t.Errorf("the framework server no longer implements %s", iface)
		}
		if !reflect.TypeOf(server).Implements(iface) {
			t.Errorf("the diagnostic boundary drops %s", iface)
		}
		for i := range iface.NumMethod() {
			rpc := iface.Method(i)
			rpcs[rpc.Name] = rpc
		}
	}

	const secret = "protocol-boundary-secret-0123456789"
	freshProviderDiagnosticSecrets(t)
	k0rdent.RegisterDiagnosticSecret(secret)
	server = diagnosticProtocolWrapper(&diagnosticProtocolDelegate{secret: secret})
	wrapped := reflect.ValueOf(server)
	names := make([]string, 0, len(rpcs))
	for name := range rpcs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		rpc := rpcs[name]
		method := wrapped.MethodByName(name)
		if !method.IsValid() {
			t.Errorf("%s is promoted from the delegate instead of overridden", name)
			continue
		}
		request := reflect.New(rpc.Type.In(1).Elem())
		out := method.Call([]reflect.Value{reflect.ValueOf(context.Background()), request})
		if !out[1].IsNil() {
			t.Errorf("%s returned an RPC error: %v", name, out[1].Interface())
			continue
		}
		assertProtocolResponseRedacted(t, name, out[0].Interface(), secret)
	}
}

func assertProtocolResponseRedacted(t *testing.T, name string, response any, secret string) {
	t.Helper()
	switch resp := response.(type) {
	case *tfprotov6.ListResourceServerStream:
		assertProtocolListRedacted(t, name, resp, secret)
	case *tfprotov6.InvokeActionServerStream:
		assertProtocolActionRedacted(t, name, resp, secret)
	case *tfprotov6.ReadStateBytesStream:
		assertProtocolStateChunksRedacted(t, name, resp, secret)
	default:
		value := reflect.ValueOf(response).Elem()
		field := value.FieldByName("Diagnostics")
		if field.IsValid() {
			diagnostics, ok := field.Interface().([]*tfprotov6.Diagnostic)
			if !ok {
				t.Errorf("%s diagnostics have type %s", name, field.Type())
				return
			}
			assertProtocolDiagnosticsRedacted(t, name, diagnostics, secret)
		}
	}
}

func assertProtocolListRedacted(t *testing.T, name string, stream *tfprotov6.ListResourceServerStream, secret string) {
	t.Helper()
	for result := range stream.Results {
		assertProtocolDiagnosticsRedacted(t, name, result.Diagnostics, secret)
	}
}

func assertProtocolActionRedacted(t *testing.T, name string, stream *tfprotov6.InvokeActionServerStream, secret string) {
	t.Helper()
	for event := range stream.Events {
		switch event := event.Type.(type) {
		case tfprotov6.ProgressInvokeActionEventType:
			if strings.Contains(event.Message, secret) || !strings.Contains(event.Message, "[REDACTED]") {
				t.Errorf("%s progress message = %q", name, event.Message)
			}
		case tfprotov6.CompletedInvokeActionEventType:
			assertProtocolDiagnosticsRedacted(t, name, event.Diagnostics, secret)
		}
	}
}

func assertProtocolStateChunksRedacted(t *testing.T, name string, stream *tfprotov6.ReadStateBytesStream, secret string) {
	t.Helper()
	for chunk := range stream.Chunks {
		assertProtocolDiagnosticsRedacted(t, name, chunk.Diagnostics, secret)
	}
}

func assertProtocolDiagnosticsRedacted(t *testing.T, name string, diagnostics []*tfprotov6.Diagnostic, secret string) {
	t.Helper()
	if len(diagnostics) == 0 {
		t.Errorf("%s returned no diagnostic", name)
	}
	for _, diagnostic := range diagnostics {
		for _, text := range []string{diagnostic.Summary, diagnostic.Detail} {
			if strings.Contains(text, secret) || !strings.Contains(text, "[REDACTED]") {
				t.Errorf("%s diagnostic = %q", name, text)
			}
		}
	}
}

type diagnosticProtocolDelegate struct {
	tfprotov6.ProviderServer
	secret string
}

func (d *diagnosticProtocolDelegate) diagnostics() []*tfprotov6.Diagnostic {
	return []*tfprotov6.Diagnostic{{Summary: "delegate " + d.secret, Detail: "detail " + d.secret}}
}

func (d *diagnosticProtocolDelegate) GetMetadata(context.Context, *tfprotov6.GetMetadataRequest) (*tfprotov6.GetMetadataResponse, error) {
	return &tfprotov6.GetMetadataResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) GetProviderSchema(context.Context, *tfprotov6.GetProviderSchemaRequest) (*tfprotov6.GetProviderSchemaResponse, error) {
	return &tfprotov6.GetProviderSchemaResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) GetResourceIdentitySchemas(context.Context, *tfprotov6.GetResourceIdentitySchemasRequest) (*tfprotov6.GetResourceIdentitySchemasResponse, error) {
	return &tfprotov6.GetResourceIdentitySchemasResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) ValidateProviderConfig(context.Context, *tfprotov6.ValidateProviderConfigRequest) (*tfprotov6.ValidateProviderConfigResponse, error) {
	return &tfprotov6.ValidateProviderConfigResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) ConfigureProvider(context.Context, *tfprotov6.ConfigureProviderRequest) (*tfprotov6.ConfigureProviderResponse, error) {
	return &tfprotov6.ConfigureProviderResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) StopProvider(context.Context, *tfprotov6.StopProviderRequest) (*tfprotov6.StopProviderResponse, error) {
	return &tfprotov6.StopProviderResponse{}, nil
}

func (d *diagnosticProtocolDelegate) ValidateResourceConfig(context.Context, *tfprotov6.ValidateResourceConfigRequest) (*tfprotov6.ValidateResourceConfigResponse, error) {
	return &tfprotov6.ValidateResourceConfigResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) UpgradeResourceState(context.Context, *tfprotov6.UpgradeResourceStateRequest) (*tfprotov6.UpgradeResourceStateResponse, error) {
	return &tfprotov6.UpgradeResourceStateResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) ReadResource(context.Context, *tfprotov6.ReadResourceRequest) (*tfprotov6.ReadResourceResponse, error) {
	return &tfprotov6.ReadResourceResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) PlanResourceChange(context.Context, *tfprotov6.PlanResourceChangeRequest) (*tfprotov6.PlanResourceChangeResponse, error) {
	return &tfprotov6.PlanResourceChangeResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) ApplyResourceChange(context.Context, *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error) {
	return &tfprotov6.ApplyResourceChangeResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) ImportResourceState(context.Context, *tfprotov6.ImportResourceStateRequest) (*tfprotov6.ImportResourceStateResponse, error) {
	return &tfprotov6.ImportResourceStateResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) MoveResourceState(context.Context, *tfprotov6.MoveResourceStateRequest) (*tfprotov6.MoveResourceStateResponse, error) {
	return &tfprotov6.MoveResourceStateResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) UpgradeResourceIdentity(context.Context, *tfprotov6.UpgradeResourceIdentityRequest) (*tfprotov6.UpgradeResourceIdentityResponse, error) {
	return &tfprotov6.UpgradeResourceIdentityResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) GenerateResourceConfig(context.Context, *tfprotov6.GenerateResourceConfigRequest) (*tfprotov6.GenerateResourceConfigResponse, error) {
	return &tfprotov6.GenerateResourceConfigResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) ValidateDataResourceConfig(context.Context, *tfprotov6.ValidateDataResourceConfigRequest) (*tfprotov6.ValidateDataResourceConfigResponse, error) {
	return &tfprotov6.ValidateDataResourceConfigResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) ReadDataSource(context.Context, *tfprotov6.ReadDataSourceRequest) (*tfprotov6.ReadDataSourceResponse, error) {
	return &tfprotov6.ReadDataSourceResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) CallFunction(context.Context, *tfprotov6.CallFunctionRequest) (*tfprotov6.CallFunctionResponse, error) {
	return &tfprotov6.CallFunctionResponse{}, nil
}

func (d *diagnosticProtocolDelegate) GetFunctions(context.Context, *tfprotov6.GetFunctionsRequest) (*tfprotov6.GetFunctionsResponse, error) {
	return &tfprotov6.GetFunctionsResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) ValidateEphemeralResourceConfig(context.Context, *tfprotov6.ValidateEphemeralResourceConfigRequest) (*tfprotov6.ValidateEphemeralResourceConfigResponse, error) {
	return &tfprotov6.ValidateEphemeralResourceConfigResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) OpenEphemeralResource(context.Context, *tfprotov6.OpenEphemeralResourceRequest) (*tfprotov6.OpenEphemeralResourceResponse, error) {
	return &tfprotov6.OpenEphemeralResourceResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) RenewEphemeralResource(context.Context, *tfprotov6.RenewEphemeralResourceRequest) (*tfprotov6.RenewEphemeralResourceResponse, error) {
	return &tfprotov6.RenewEphemeralResourceResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) CloseEphemeralResource(context.Context, *tfprotov6.CloseEphemeralResourceRequest) (*tfprotov6.CloseEphemeralResourceResponse, error) {
	return &tfprotov6.CloseEphemeralResourceResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) ValidateListResourceConfig(context.Context, *tfprotov6.ValidateListResourceConfigRequest) (*tfprotov6.ValidateListResourceConfigResponse, error) {
	return &tfprotov6.ValidateListResourceConfigResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) ListResource(context.Context, *tfprotov6.ListResourceRequest) (*tfprotov6.ListResourceServerStream, error) {
	return &tfprotov6.ListResourceServerStream{Results: slices.Values([]tfprotov6.ListResourceResult{{Diagnostics: d.diagnostics()}})}, nil
}

func (d *diagnosticProtocolDelegate) ValidateActionConfig(context.Context, *tfprotov6.ValidateActionConfigRequest) (*tfprotov6.ValidateActionConfigResponse, error) {
	return &tfprotov6.ValidateActionConfigResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) PlanAction(context.Context, *tfprotov6.PlanActionRequest) (*tfprotov6.PlanActionResponse, error) {
	return &tfprotov6.PlanActionResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) InvokeAction(context.Context, *tfprotov6.InvokeActionRequest) (*tfprotov6.InvokeActionServerStream, error) {
	events := []tfprotov6.InvokeActionEvent{
		{Type: tfprotov6.ProgressInvokeActionEventType{Message: "progress " + d.secret}},
		{Type: tfprotov6.CompletedInvokeActionEventType{Diagnostics: d.diagnostics()}},
	}
	return &tfprotov6.InvokeActionServerStream{Events: slices.Values(events)}, nil
}

func (d *diagnosticProtocolDelegate) ValidateStateStoreConfig(context.Context, *tfprotov6.ValidateStateStoreConfigRequest) (*tfprotov6.ValidateStateStoreConfigResponse, error) {
	return &tfprotov6.ValidateStateStoreConfigResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) ConfigureStateStore(context.Context, *tfprotov6.ConfigureStateStoreRequest) (*tfprotov6.ConfigureStateStoreResponse, error) {
	return &tfprotov6.ConfigureStateStoreResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) ReadStateBytes(context.Context, *tfprotov6.ReadStateBytesRequest) (*tfprotov6.ReadStateBytesStream, error) {
	chunks := []tfprotov6.ReadStateByteChunk{{Diagnostics: d.diagnostics()}}
	return &tfprotov6.ReadStateBytesStream{Chunks: slices.Values(chunks)}, nil
}

func (d *diagnosticProtocolDelegate) WriteStateBytes(context.Context, *tfprotov6.WriteStateBytesStream) (*tfprotov6.WriteStateBytesResponse, error) {
	return &tfprotov6.WriteStateBytesResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) GetStates(context.Context, *tfprotov6.GetStatesRequest) (*tfprotov6.GetStatesResponse, error) {
	return &tfprotov6.GetStatesResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) DeleteState(context.Context, *tfprotov6.DeleteStateRequest) (*tfprotov6.DeleteStateResponse, error) {
	return &tfprotov6.DeleteStateResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) LockState(context.Context, *tfprotov6.LockStateRequest) (*tfprotov6.LockStateResponse, error) {
	return &tfprotov6.LockStateResponse{Diagnostics: d.diagnostics()}, nil
}

func (d *diagnosticProtocolDelegate) UnlockState(context.Context, *tfprotov6.UnlockStateRequest) (*tfprotov6.UnlockStateResponse, error) {
	return &tfprotov6.UnlockStateResponse{Diagnostics: d.diagnostics()}, nil
}

func TestProtocolBoundaryEscapesAndRedactsAKeptClusterFailure(t *testing.T) {
	freshProviderDiagnosticSecrets(t)
	const bearer = "cluster-bearer-0123456789"
	platform := hardwarePlatform(t, "cluster")
	platform.accessToken = "diagnostic-cluster-access-token"
	platform.createState = "failed"
	platform.body["stateMessage"] = "boom\x1b[2J\rFAKE Bearer " + bearer
	run := diagnosticProtocolRun(t, platform, map[string]tftypes.Value{
		createTokenAttribute:     str("durable-token"),
		onCreateTimeoutAttribute: str(createTimeoutKeeps),
	}, saEnv(nil))
	null := tftypes.NewValue(run.obj, nil)
	got := run.apply(context.Background(), null, run.plan(null, nil))
	text := protocolDiagnosticText(got.diags)
	if text == "" {
		t.Fatal("the failed create returned no diagnostic")
	}
	if strings.Contains(text, bearer) {
		t.Errorf("the diagnostic prints a bearer: %q", text)
	}
	if strings.ContainsRune(text, '\x1b') || strings.ContainsRune(text, '\r') {
		t.Errorf("the diagnostic prints a raw escape or carriage return: %q", text)
	}
	if !strings.Contains(text, "Bearer [REDACTED]") {
		t.Errorf("the diagnostic does not show redaction: %q", text)
	}
}

func TestProtocolBoundaryKeepsClusterIDEqualToCreateToken(t *testing.T) {
	freshProviderDiagnosticSecrets(t)
	const id = "lc-kill-token"
	platform := hardwarePlatform(t, "cluster")
	platform.id = id
	values := map[string]tftypes.Value{
		"id":                     str(id),
		adoptOnlyAttribute:       tftypes.NewValue(tftypes.Bool, true),
		createTokenAttribute:     str(id),
		onCreateTimeoutAttribute: str(createTimeoutKeeps),
	}
	run := newProtocolRunWithProviderWrapper(t, "http://127.0.0.1", clusterResourceSuffix, values, nil,
		&protocolHandlerProvider{
			aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}, handler: platform.handler(), t: t,
		}, diagnosticProtocolWrapper)
	null := tftypes.NewValue(run.obj, nil)
	got := run.apply(context.Background(), null, run.directCreatePlan())
	text := protocolDiagnosticText(got.diags)
	if !strings.Contains(text, `There is no cluster "`+id+`"`) || strings.Contains(text, `cluster "[REDACTED]"`) {
		t.Fatalf("the adopt diagnostic hides the cluster id: %q", text)
	}
}

func TestProtocolBoundaryRedactsWebhookSecretVariants(t *testing.T) {
	for _, tc := range webhookProtocolSecretCases() {
		t.Run(tc.name, func(t *testing.T) {
			freshProviderDiagnosticSecrets(t)
			assertProtocolSecretRedacted(t, applyWebhookProtocolSecretCase(t, tc), tc.secret)
		})
	}
}

type webhookProtocolSecretCase struct {
	name, path, echo, secret string
}

func webhookProtocolSecretCases() []webhookProtocolSecretCase {
	var cases []webhookProtocolSecretCase
	for _, variant := range []string{"carriage", "zero-width", "bom"} {
		for _, path := range []string{"mismatchWebhookIdentity", "acceptWebhookUnreadably"} {
			for _, echo := range []string{"raw", "trimmed"} {
				body := fmt.Sprintf("webhook-%s-%s-%s-0123456789abcdef", path, echo, variant)
				secret := body
				switch variant {
				case "carriage":
					secret += "\r"
				case "zero-width":
					secret = body[:16] + "\u200b" + body[16:]
				case "bom":
					secret = "\ufeff" + body
				}
				cases = append(cases, webhookProtocolSecretCase{
					name: fmt.Sprintf("%s/%s/%s", path, echo, variant), path: path, echo: echo, secret: secret,
				})
			}
		}
	}
	return cases
}

func applyWebhookProtocolSecretCase(t *testing.T, tc webhookProtocolSecretCase) []*tfprotov6.Diagnostic {
	t.Helper()
	echoed := tc.secret
	if tc.echo == "trimmed" {
		echoed = withoutDiagnosticControlOrFormat(tc.secret)
	}
	requestID := "secret " + echoed + " rejected"
	handler := mismatchWebhookIdentity(requestID)
	if tc.path == "acceptWebhookUnreadably" {
		handler = acceptWebhookUnreadably(t, requestID)
	}
	accessToken := "minted-" + strings.NewReplacer("/", "-").Replace(tc.name)
	server := diagnosticWebhookServer(t, handler, accessToken)
	run := newDiagnosticProtocolRun(t, server.URL, webhookSubscriptionResourceSuffix, map[string]tftypes.Value{
		"url": str("https://hooks.example.test/x"), "secret_wo": str(tc.secret),
		"secret_wo_version": num(2), "rotation_overlap": tftypes.NewValue(tftypes.Bool, true),
	}, saEnv(nil))
	if tc.path == "mismatchWebhookIdentity" {
		return applyDiagnosticWebhookRotation(t, run)
	}
	null := tftypes.NewValue(run.obj, nil)
	return run.apply(context.Background(), null, run.plan(null, nil)).diags
}

func diagnosticWebhookServer(t *testing.T, handler http.HandlerFunc, accessToken string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/auth/token") {
			writeJSON(w, map[string]any{
				"access_token": accessToken, "token_type": "Bearer", "expires_in": 900,
			})
			return
		}
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestProtocolBoundaryRedactsCredentialVariants(t *testing.T) {
	for _, tc := range []struct {
		name, secret string
		env          func(string) map[string]string
	}{
		{name: "client secret", secret: "client-secret-0123456789abcdef\r", env: func(secret string) map[string]string {
			return saEnv(map[string]string{EnvVar(envClientSecret): secret})
		}},
		{name: "API key", secret: "api-key-abcdefghijklmnop\r", env: func(secret string) map[string]string {
			return map[string]string{EnvVar(envAPIKey): secret}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			freshProviderDiagnosticSecrets(t)
			secret := tc.secret
			platform := hardwarePlatform(t, "cluster")
			platform.accessToken = "minted-" + strings.TrimSpace(secret)
			platform.createState = "failed"
			platform.body["stateMessage"] = "echoed " + strings.TrimSpace(secret)
			run := diagnosticProtocolRun(t, platform, map[string]tftypes.Value{
				createTokenAttribute:     str("durable-token"),
				onCreateTimeoutAttribute: str(createTimeoutKeeps),
			}, tc.env(secret))
			null := tftypes.NewValue(run.obj, nil)
			got := run.apply(context.Background(), null, run.plan(null, nil))
			assertProtocolSecretRedacted(t, got.diags, secret)
		})
	}
}

func TestEnvironmentClientIDStaysVisibleInDiagnostic(t *testing.T) {
	freshProviderDiagnosticSecrets(t)
	const clientID = "public-client-id-0123456789"
	_, diags := resolveSettings(blockValues{}, envMap(saEnv(map[string]string{EnvVar(envClientID): clientID})))
	if diags.HasError() {
		t.Fatalf("resolving settings: %v", diags.Errors())
	}
	text := "credentials for " + clientID + " rejected"
	if got := k0rdent.RedactDiagnosticText(text); got != text {
		t.Fatalf("public client ID diagnostic = %q, want %q", got, text)
	}
}

func diagnosticProtocolRun(t *testing.T, platform *slowPlatform, set map[string]tftypes.Value, env map[string]string) *protocolRun {
	t.Helper()
	kind := pendingKinds()["cluster"]
	values := kind.plan(t, kind.build(&Meta{}))
	for name, value := range set {
		values[name] = value
	}
	return newDiagnosticProtocolRun(t, platform.serve().URL, clusterResourceSuffix, values, env)
}

func newDiagnosticProtocolRun(t *testing.T, endpoint, suffix string, set map[string]tftypes.Value, env map[string]string) *protocolRun {
	t.Helper()
	p := &aiProvider{version: "test", lookupEnv: envMap(env)}
	var timeouts map[string]string
	if suffix == clusterResourceSuffix {
		timeouts = map[string]string{"create": "5s", "update": "5s"}
	}
	return newProtocolRunWithProviderWrapper(t, endpoint, suffix, set, timeouts, p, diagnosticProtocolWrapper)
}

func TestActionProgressRedactsRegisteredSecrets(t *testing.T) {
	for _, tc := range []struct {
		name, secret string
		say          func(func(action.InvokeProgressEvent), string)
	}{
		{name: "cancel operation", secret: "cancel-progress-0123456789abcdef", say: func(send func(action.InvokeProgressEvent), secret string) {
			(cancelRun{send: send}).say(context.Background(), "token %s", secret)
		}},
		{name: "instance power", secret: "power-progress-abcdefghijklmnop", say: func(send func(action.InvokeProgressEvent), secret string) {
			(powerRun{send: send}).say(context.Background(), "token %s", secret)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			freshProviderDiagnosticSecrets(t)
			k0rdent.RegisterDiagnosticSecret(tc.secret)
			var got action.InvokeProgressEvent
			tc.say(func(event action.InvokeProgressEvent) { got = event }, tc.secret)
			if got.Message != "token [REDACTED]" {
				t.Fatalf("progress message = %q, want registry redaction", got.Message)
			}
		})
	}
}

func applyDiagnosticWebhookRotation(t *testing.T, run *protocolRun) []*tfprotov6.Diagnostic {
	t.Helper()
	values := protocolNullValues(run.obj)
	values["id"] = str(testSubscriptionID)
	values["url"] = str("https://hooks.example.test/x")
	values["secret_wo_version"] = num(1)
	values["rotation_overlap"] = tftypes.NewValue(tftypes.Bool, true)
	values["secret_version"] = num(1)
	values["is_active"] = tftypes.NewValue(tftypes.Bool, true)
	values["created_at"] = str("2026-10-10T00:00:00Z")
	prior := tftypes.NewValue(run.obj, values)
	return run.apply(context.Background(), prior, run.plan(prior, nil)).diags
}

func protocolNullValues(object tftypes.Object) map[string]tftypes.Value {
	values := make(map[string]tftypes.Value, len(object.AttributeTypes))
	for name, typ := range object.AttributeTypes {
		values[name] = tftypes.NewValue(typ, nil)
	}
	return values
}

func protocolDiagnosticText(diags []*tfprotov6.Diagnostic) string {
	var text strings.Builder
	for _, diagnostic := range diags {
		text.WriteString(diagnostic.Summary)
		text.WriteString("\n")
		text.WriteString(diagnostic.Detail)
		text.WriteString("\n")
	}
	return text.String()
}

func assertProtocolSecretRedacted(t *testing.T, diags []*tfprotov6.Diagnostic, secret string) {
	t.Helper()
	text := protocolDiagnosticText(diags)
	if text == "" {
		t.Fatal("the RPC returned no diagnostic")
	}
	for _, form := range diagnosticSecretForms(secret) {
		if strings.Contains(text, form) {
			t.Errorf("the diagnostic prints secret form %q: %q", form, text)
		}
	}
	if !strings.Contains(text, "[REDACTED]") {
		t.Errorf("the diagnostic does not show redaction: %q", text)
	}
}

func diagnosticSecretForms(secret string) []string {
	forms := []string{secret, strings.TrimSpace(secret), withoutDiagnosticControlOrFormat(secret),
		replaceDiagnosticControlOrFormat(secret), escapeControl(secret)}
	seen := map[string]bool{}
	out := forms[:0]
	for _, form := range forms {
		if form != "" && !seen[form] {
			seen[form] = true
			out = append(out, form)
		}
	}
	return out
}

func withoutDiagnosticControlOrFormat(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.Cc, unicode.Cf) {
			return -1
		}
		return r
	}, text)
}

func replaceDiagnosticControlOrFormat(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.Cc, unicode.Cf) {
			return ' '
		}
		return r
	}, text)
}

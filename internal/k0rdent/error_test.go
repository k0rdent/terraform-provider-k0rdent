package k0rdent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func response(status int, body string, header http.Header) *http.Response {
	if header == nil {
		header = http.Header{}
	}
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     header,
	}
}

// Every status the platform documents for the operations a provider calls, in
// the contract envelope. The reasons and detail shapes are the ones named in
// the contract's own descriptions, so a change upstream shows up here.
func TestAPIError_ContractEnvelope(t *testing.T) {
	tests := []contractErrorCase{
		{
			name:     "400 bad request",
			status:   http.StatusBadRequest,
			body:     `{"error":{"code":400,"message":"malformed request body","requestId":"req-400"}}`,
			wantCode: 400, wantMsg: "malformed request body", wantReqID: "req-400",
		},
		{
			name:     "401 invalid credential",
			status:   http.StatusUnauthorized,
			body:     `{"error":{"code":401,"message":"invalid client credentials","requestId":"req-401"}}`,
			wantCode: 401, wantMsg: "invalid client credentials", wantReqID: "req-401",
		},
		{
			name:   "403 carries a top-level reason",
			status: http.StatusForbidden,
			body: `{"error":{"code":403,"message":"non-interactive principals may not mint credentials",` +
				`"reason":"NON_INTERACTIVE_PRINCIPAL","requestId":"req-403"}}`,
			wantCode: 403, wantMsg: "non-interactive principals may not mint credentials",
			wantReason: "NON_INTERACTIVE_PRINCIPAL", wantReqID: "req-403",
		},
		{
			name:     "404 not found is not collapsed",
			status:   http.StatusNotFound,
			body:     `{"error":{"code":404,"message":"cluster not found","requestId":"req-404"}}`,
			wantCode: 404, wantMsg: "cluster not found", wantReqID: "req-404",
		},
		{
			name:   "409 carries a per-detail reason and metadata",
			status: http.StatusConflict,
			body: `{"error":{"code":409,"message":"batch already in flight",` +
				`"details":[{"reason":"BATCH_IN_PROGRESS","message":"retry after the batch settles",` +
				`"metadata":{"batchId":"batch-7"}}],"requestId":"req-409"}}`,
			wantCode: 409, wantMsg: "batch already in flight",
			wantDetail: []string{"BATCH_IN_PROGRESS"}, wantReqID: "req-409",
		},
		{
			name:   "422 carries both a top-level and a per-detail reason",
			status: http.StatusUnprocessableEntity,
			body: `{"error":{"code":422,"message":"not enough servers","reason":"DOMAIN_NOT_OWNED",` +
				`"details":[{"reason":"INSUFFICIENT_CAPACITY","metadata":{"reservationErrorCode":"not_enough_servers"}},` +
				`{"reason":"INVALID_CONFIGURATION"}],"requestId":"req-422"}}`,
			wantCode: 422, wantMsg: "not enough servers", wantReason: "DOMAIN_NOT_OWNED",
			wantDetail: []string{"INSUFFICIENT_CAPACITY", "INVALID_CONFIGURATION"}, wantReqID: "req-422",
		},
		{
			name:   "empty contract details win over a gateway message",
			status: http.StatusForbidden,
			body:   `{"error":{"details":[]},"message":"gateway message"}`,
		},
		{
			name:     "500 internal",
			status:   http.StatusInternalServerError,
			body:     `{"error":{"code":500,"message":"internal error","requestId":"req-500"}}`,
			wantCode: 500, wantMsg: "internal error", wantReqID: "req-500",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			checkContractError(t, tc)
		})
	}
}

type contractErrorCase struct {
	name       string
	status     int
	body       string
	wantCode   int
	wantMsg    string
	wantReason string
	wantDetail []string
	wantReqID  string
}

func checkContractError(t *testing.T, tc contractErrorCase) {
	t.Helper()
	err := CheckResponse(response(tc.status, tc.body, nil), []byte(tc.body))
	if err == nil {
		t.Fatalf("CheckResponse returned nil for status %d", tc.status)
	}
	var e *APIError
	if !errors.As(err, &e) {
		t.Fatalf("error is %T, want *APIError", err)
	}
	if e.Envelope != EnvelopeContract {
		t.Errorf("Envelope = %q, want %q", e.Envelope, EnvelopeContract)
	}
	if e.StatusCode != tc.status {
		t.Errorf("StatusCode = %d, want %d", e.StatusCode, tc.status)
	}
	if e.Code != tc.wantCode {
		t.Errorf("Code = %d, want %d", e.Code, tc.wantCode)
	}
	if e.Message != tc.wantMsg {
		t.Errorf("Message = %q, want %q", e.Message, tc.wantMsg)
	}
	if e.Reason != tc.wantReason {
		t.Errorf("Reason = %q, want %q", e.Reason, tc.wantReason)
	}
	if e.RequestID != tc.wantReqID {
		t.Errorf("RequestID = %q, want %q", e.RequestID, tc.wantReqID)
	}
	checkContractReasons(t, e, tc.wantReason, tc.wantDetail)
}

func checkContractReasons(t *testing.T, e *APIError, reason string, details []string) {
	t.Helper()
	got := e.DetailReasons()
	if len(got) != len(details) {
		t.Fatalf("DetailReasons() = %v, want %v", got, details)
	}
	for i := range got {
		if got[i] != details[i] {
			t.Errorf("DetailReasons()[%d] = %q, want %q", i, got[i], details[i])
		}
	}
	for _, want := range append([]string{reason}, details...) {
		if want != "" && !e.HasReason(want) {
			t.Errorf("HasReason(%q) = false, want true", want)
		}
	}
}

// The gateway denies some requests before any service is reached and answers
// with a bare {"message": ...}, which is not the contract envelope. Decoding
// only the contract shape would leave Message empty on exactly these failures.
func TestAPIError_GatewayEnvelope(t *testing.T) {
	statuses := []int{
		http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusConflict,
		http.StatusUnprocessableEntity,
		http.StatusInternalServerError,
	}
	for _, status := range statuses {
		t.Run(http.StatusText(status), func(t *testing.T) {
			checkGatewayError(t, status)
		})
	}
}

func TestStructuredDetailsIsSafeWithoutAServiceError(t *testing.T) {
	var noError *APIError
	if got := noError.StructuredDetails(); got != nil {
		t.Fatalf("nil API error reported structured details: %+v", got)
	}
	gateway := &APIError{
		Envelope: EnvelopeGateway,
		Body:     []byte(`{"message":"gateway refusal","error":{"details":[{"reason":"INTERNAL_DETAIL"}]}}`),
	}
	if got := gateway.StructuredDetails(); got != nil {
		t.Fatalf("gateway reported service details: %+v", got)
	}
}

func checkGatewayError(t *testing.T, status int) {
	t.Helper()
	const body = `{"message":"You cannot consume this service"}`
	err := CheckResponse(response(status, body, nil), []byte(body))
	var e *APIError
	if !errors.As(err, &e) {
		t.Fatalf("error is %T, want *APIError", err)
	}
	if e.Envelope != EnvelopeGateway {
		t.Errorf("Envelope = %q, want %q", e.Envelope, EnvelopeGateway)
	}
	if e.Message != "You cannot consume this service" {
		t.Errorf("Message = %q, want the gateway message", e.Message)
	}
	if e.StatusCode != status {
		t.Errorf("StatusCode = %d, want %d", e.StatusCode, status)
	}
	// The gateway envelope carries no code; do not synthesise one
	// from the status, or a caller cannot tell what the server said.
	if e.Code != 0 {
		t.Errorf("Code = %d, want 0 for the gateway envelope", e.Code)
	}
	if !strings.Contains(e.Error(), "You cannot consume this service") {
		t.Errorf("Error() = %q, want it to carry the message", e.Error())
	}
}

func TestAPIError_RequestIDFromHeader(t *testing.T) {
	tests := []struct {
		name   string
		body   string
		header http.Header
		want   string
	}{
		{
			name:   "body wins over header",
			body:   `{"error":{"code":403,"message":"denied","requestId":"from-body"}}`,
			header: http.Header{"X-Kong-Request-Id": {"from-kong"}},
			want:   "from-body",
		},
		{
			name:   "kong header when the body carries none",
			body:   `{"error":{"code":403,"message":"denied"}}`,
			header: http.Header{"X-Kong-Request-Id": {"from-kong"}},
			want:   "from-kong",
		},
		{
			name:   "service header when there is no kong header",
			body:   `{"message":"denied at the gateway"}`,
			header: http.Header{"X-Request-Id": {"from-service"}},
			want:   "from-service",
		},
		{
			name:   "gateway body wins over headers",
			body:   `{"message":"denied at the gateway","requestId":"gateway-body"}`,
			header: http.Header{"X-Kong-Request-Id": {"from-kong"}},
			want:   "gateway-body",
		},
		{
			name:   "kong header preferred over the service header",
			body:   ``,
			header: http.Header{"X-Request-Id": {"from-service"}, "X-Kong-Request-Id": {"from-kong"}},
			want:   "from-kong",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := NewAPIError(response(http.StatusForbidden, tc.body, tc.header), []byte(tc.body))
			if e.RequestID != tc.want {
				t.Errorf("RequestID = %q, want %q", e.RequestID, tc.want)
			}
		})
	}
}

func TestAPIError_UndecodableBodies(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"empty", ``},
		{"html error page", `<html><body>502 Bad Gateway</body></html>`},
		{"json without either envelope", `{"detail":"something else"}`},
		{"oauth code outside the token endpoint", `{"error":"invalid_grant"}`},
		{"truncated json", `{"error":{"code":500,`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			header := http.Header{"Content-Type": {"application/json"}}
			e := NewAPIErrorForOperation(response(http.StatusInternalServerError, tc.body, header), []byte(tc.body), "getCluster")
			if e.Envelope != EnvelopeNone {
				t.Errorf("Envelope = %q, want %q", e.Envelope, EnvelopeNone)
			}
			if string(e.Body) != tc.body {
				t.Errorf("Body = %q, want the raw body preserved", e.Body)
			}
			if !strings.Contains(e.Error(), "no decodable error body") {
				t.Errorf("Error() = %q, want it to say the body did not decode", e.Error())
			}
		})
	}
}

func TestCheckResponse_Success(t *testing.T) {
	for _, status := range []int{200, 201, 202, 204, 299} {
		if err := CheckResponse(response(status, ``, nil), nil); err != nil {
			t.Errorf("CheckResponse(%d) = %v, want nil", status, err)
		}
	}
	// A 3xx is not success. The client follows redirects via net/http, so a
	// 3xx reaching here is something the caller must see rather than a
	// status to swallow.
	if err := CheckResponse(response(304, ``, nil), nil); err == nil {
		t.Error("CheckResponse(304) = nil, want an error")
	}
}

func TestAPIError_DoesNotInterpretStatus(t *testing.T) {
	// D4: the client collapses no status. A 404 is an error like any other,
	// not a nil result, because in Terraform "absent" and "failed to read"
	// lead to opposite actions.
	body := `{"error":{"code":404,"message":"cluster not found"}}`
	err := CheckResponse(response(http.StatusNotFound, body, nil), []byte(body))
	if err == nil {
		t.Fatal("CheckResponse(404) = nil; a 404 must reach the caller")
	}
	var e *APIError
	if !errors.As(err, &e) || e.StatusCode != http.StatusNotFound {
		t.Fatalf("got %v, want an *APIError carrying 404", err)
	}
}

// RequestIDFromHeader is the same lookup NewAPIError falls back to, so a
// caller quoting the id of a response that isn't an error, or that it never
// decoded, names the same id the error would have.
func TestRequestIDFromHeader(t *testing.T) {
	tests := []struct {
		name   string
		header http.Header
		want   string
	}{
		{"kong header preferred over the service header",
			http.Header{"X-Request-Id": {"from-service"}, "X-Kong-Request-Id": {"from-kong"}}, "from-kong"},
		{"service header when there is no kong header", http.Header{"X-Request-Id": {"from-service"}}, "from-service"},
		{"an empty kong header falls through", http.Header{"X-Kong-Request-Id": {""}, "X-Request-Id": {"from-service"}}, "from-service"},
		{"neither header", http.Header{"Content-Type": {"application/json"}}, ""},
		{"no header at all", nil, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := RequestIDFromHeader(tc.header); got != tc.want {
				t.Errorf("RequestIDFromHeader = %q, want %q", got, tc.want)
			}
			e := NewAPIError(response(http.StatusForbidden, "", tc.header), nil)
			if e.RequestID != tc.want {
				t.Errorf("NewAPIError fell back to %q, RequestIDFromHeader says %q", e.RequestID, tc.want)
			}
		})
	}
}

// Only a service answers in the contract envelope. A gateway denial, a
// router's 404 or an HTML error page didn't reach one, and FromService is
// how a caller tells "the service said so" from "something in front of it
// did".
func TestAPIError_FromService(t *testing.T) {
	tests := []struct {
		name string
		body string
		want bool
	}{
		{"contract envelope", `{"error":{"code":404,"message":"cluster not found"}}`, true},
		{"contract envelope with only a reason", `{"error":{"reason":"PROJECT_REGION_MISMATCH"}}`, true},
		{"gateway envelope", `{"message":"no Route matched with those values"}`, false},
		{"html error page", `<html><body>404 Not Found</body></html>`, false},
		{"empty body", ``, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := NewAPIError(response(http.StatusNotFound, tc.body, nil), []byte(tc.body))
			if got := e.FromService(); got != tc.want {
				t.Errorf("FromService() = %v, want %v (envelope %q)", got, tc.want, e.Envelope)
			}
		})
	}
}

// A caller that prints the request id on its own line needs the rest of the
// error's text without a second copy of it. Everything else Error() says has
// to survive.
func TestAPIError_ErrorWithoutRequestID(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "the id was one note among others",
			body: `{"error":{"code":409,"message":"in use","reason":"CONFLICT_IN_USE",` +
				`"details":[{"reason":"BATCH_IN_PROGRESS"}],"requestId":"rid-409"}}`,
			want: "Conflict: in use (reason CONFLICT_IN_USE; detail reasons BATCH_IN_PROGRESS)",
		},
		{
			name: "the id was the only note",
			body: `{"error":{"code":409,"message":"in use","requestId":"rid-409"}}`,
			want: "Conflict: in use",
		},
		{
			name: "the id came from a header",
			body: `{"message":"denied at the gateway"}`,
			want: "Conflict: denied at the gateway",
		},
		{
			name: "an undecodable body still says so",
			body: `<html></html>`,
			want: "Conflict (no decodable error body)",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			header := http.Header{"X-Kong-Request-Id": {"rid-409"}}
			e := NewAPIError(response(http.StatusConflict, tc.body, header), []byte(tc.body))
			if got := e.ErrorWithoutRequestID(); got != tc.want {
				t.Errorf("ErrorWithoutRequestID() = %q, want %q", got, tc.want)
			}
			if !strings.Contains(e.Error(), "requestId rid-409") {
				t.Errorf("Error() = %q, want it to keep the request id", e.Error())
			}
		})
	}
}

func freshDiagnosticSecrets(t *testing.T) {
	t.Helper()
	ResetDiagnosticSecrets()
	t.Cleanup(ResetDiagnosticSecrets)
}

func TestRedactDiagnosticTextShortSecretsMatchWholeTokens(t *testing.T) {
	freshDiagnosticSecrets(t)
	RegisterDiagnosticSecret("abc")
	const text = "before abc after alphabet"
	const want = "before [REDACTED] after alphabet"
	if got := RedactDiagnosticText(text); got != want {
		t.Fatalf("RedactDiagnosticText(%q) = %q, want %q", text, got, want)
	}
}

func TestRedactDiagnosticTextShortSecretKeepsContractions(t *testing.T) {
	freshDiagnosticSecrets(t)
	RegisterDiagnosticSecret("t")
	const text = "didn't won't t"
	const want = "didn't won't [REDACTED]"
	if got := RedactDiagnosticText(text); got != want {
		t.Fatalf("RedactDiagnosticText(%q) = %q, want %q", text, got, want)
	}
}

func TestRedactDiagnosticTextCanonicalForms(t *testing.T) {
	innerBody := "inner-0123456789abcdef"
	inner := innerBody[:8] + "\u200b" + innerBody[8:] + "\r"
	headerBody := "header-abcdefghijklmnop"
	quoted := "quote-\"double-0123456789abcdef"
	bomBody := "bom-0123456789abcdefghij"
	combinedBody := "combined-0123456789abcdef"
	combined := "\ufeff" + combinedBody[:8] + "\u200b" + combinedBody[8:] + "\r"
	repeated := "repeat-0123456789abcdefgh"
	left := "overlap-0123456789SHARED"
	right := "SHARED-abcdefghijklmnopqrst"
	for _, tc := range []struct {
		name, secret, text, want string
		other                    string
	}{
		{name: "inner format and trailing carriage return", secret: inner,
			text: EscapeDiagnosticControl(strings.TrimSpace(inner)), want: "[REDACTED]"},
		{name: "header carriage return became a space", secret: headerBody + "\r",
			text: EscapeDiagnosticControl(strings.ReplaceAll(headerBody+"\r", "\r", " ")), want: "[REDACTED] "},
		{name: "interior tab became a space", secret: "abcdefgh\tijklmnop",
			text: "auth abcdefgh ijklmnop failed", want: "auth [REDACTED] failed"},
		{name: "interior carriage return became a space", secret: "abcdefgh\rijklmnop",
			text: "header: abcdefgh ijklmnop", want: "header: [REDACTED]"},
		{name: "interior newline became a space", secret: "abcdefgh\nijklmnop",
			text: "x abcdefgh ijklmnop y", want: "x [REDACTED] y"},
		{name: "percent q with a double quote", secret: quoted, text: fmt.Sprintf("%q", quoted), want: `"[REDACTED]"`},
		{name: "whitespace run", secret: "whitespace  run-0123456789",
			text: "whitespace\u2003 \u2002run-0123456789", want: "[REDACTED]"},
		{name: "byte order mark", secret: "\ufeff" + bomBody, text: "\ufeff" + bomBody, want: "\ufeff[REDACTED]"},
		{name: "all transforms combined", secret: combined,
			text: fmt.Sprintf("%q", strings.ReplaceAll(combined, "\r", " ")), want: `"\ufeff[REDACTED] "`},
		{name: "start repeated and end", secret: repeated,
			text: repeated + " / " + repeated + " / tail " + repeated,
			want: "[REDACTED] / [REDACTED] / tail [REDACTED]"},
		{name: "overlapping secrets", secret: left, other: right,
			text: left + "-abcdefghijklmnopqrst", want: "[REDACTED]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			freshDiagnosticSecrets(t)
			RegisterDiagnosticSecret(tc.secret)
			if tc.other != "" {
				RegisterDiagnosticSecret(tc.other)
			}
			if got := RedactDiagnosticText(tc.text); got != tc.want {
				t.Fatalf("RedactDiagnosticText(%q) = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
}

func TestRedactDiagnosticTextPreservesLiteralSecretEscapes(t *testing.T) {
	for _, secret := range []string{`pass\word-0123`, `pass\nword-0123`, `pass\u200bword-0123`, `pass"word-0123`} {
		t.Run(strconv.Quote(secret), func(t *testing.T) {
			freshDiagnosticSecrets(t)
			RegisterDiagnosticSecret(secret)
			encoded, err := json.Marshal(secret)
			if err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct{ name, text, want string }{
				{name: "raw", text: "raw " + secret + " tail", want: "raw [REDACTED] tail"},
				{name: "percent q", text: "q " + strconv.Quote(secret) + " tail", want: "q \"[REDACTED]\" tail"},
				{name: "JSON", text: "json " + string(encoded) + " tail", want: "json \"[REDACTED]\" tail"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					if got := RedactDiagnosticText(tc.text); got != tc.want {
						t.Fatalf("RedactDiagnosticText(%q) = %q, want %q", tc.text, got, tc.want)
					}
				})
			}
		})
	}
}

func TestRedactDiagnosticTextTrimsSecretWhitespace(t *testing.T) {
	for _, tc := range []struct{ name, secret string }{
		{name: "ASCII space", secret: "abcdefghijkl "},
		{name: "non-breaking space", secret: "abcdefghijkl\u00a0"},
		{name: "leading and trailing Unicode whitespace", secret: "\u2003abcdefghijkl\u00a0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			freshDiagnosticSecrets(t)
			RegisterDiagnosticSecret(tc.secret)
			const text = "secret abcdefghijkl rejected"
			if got, want := RedactDiagnosticText(text), "secret [REDACTED] rejected"; got != want {
				t.Fatalf("RedactDiagnosticText(%q) = %q, want %q", text, got, want)
			}
		})
	}
}

func TestRedactDiagnosticTextReadsPastOperationIDs(t *testing.T) {
	const line = "\n\nOperation id: AWJSRRPZHF (attempt 1)"
	for _, tc := range []struct{ name, secret, text, want string }{
		{name: "split secret", secret: "AAAA11111111\n\nRequest id: BBBB22222222",
			text: "x AAAA11111111" + line + "\n\nRequest id: BBBB22222222 y", want: "x [REDACTED] y"},
		{name: "secret in one part", secret: "AAAA11111111",
			text: "x AAAA11111111" + line + "\n\nRequest id: r-1", want: "x [REDACTED]" + line + "\n\nRequest id: r-1"},
		{name: "no secret", secret: "CCCC33333333",
			text: "x" + line + "\n\nRequest id: r-1", want: "x" + line + "\n\nRequest id: r-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			freshDiagnosticSecrets(t)
			RegisterDiagnosticSecret(tc.secret)
			if got := RedactDiagnosticText(tc.text); got != tc.want {
				t.Fatalf("RedactDiagnosticText(%q) = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
}

func TestRedactDiagnosticTextPreservesLayoutAroundMatch(t *testing.T) {
	freshDiagnosticSecrets(t)
	const secret = "supersecret-0123456789"
	RegisterDiagnosticSecret(secret)
	for _, tc := range []struct{ name, text, want string }{
		{name: "newlines and tab", text: "line one:\n" + secret + "\n\tline three",
			want: "line one:\n[REDACTED]\n\tline three"},
		{name: "adjacent removed characters", text: "\u200b" + secret + "\u200b",
			want: "\u200b[REDACTED]\u200b"},
		{name: "removed characters in mid-text", text: "a\u200b" + secret + "\u200bb",
			want: "a\u200b[REDACTED]\u200bb"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := RedactDiagnosticText(tc.text); got != tc.want {
				t.Fatalf("RedactDiagnosticText(%q) = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
	for _, control := range []struct{ name, value string }{
		{name: "NUL", value: "\x00"},
		{name: "zero width space", value: "\u200b"},
		{name: "byte order mark", value: "\ufeff"},
		{name: "soft hyphen", value: "\u00ad"},
	} {
		for _, quoted := range []bool{false, true} {
			name := control.name + "/raw"
			text := "x" + control.value + secret
			want := "x" + control.value + "[REDACTED]"
			if quoted {
				name = control.name + "/percent q"
				text = strconv.Quote(text)
				want = strconv.Quote(want)
			}
			t.Run(name, func(t *testing.T) {
				if got := RedactDiagnosticText(text); got != want {
					t.Fatalf("RedactDiagnosticText(%q) = %q, want %q", text, got, want)
				}
			})
		}
	}
}

func TestRedactDiagnosticTextUnescapesJSONAndNestedForms(t *testing.T) {
	jsonString := func(value string) string {
		t.Helper()
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	for _, tc := range []struct{ name, secret, text, want string }{
		{name: "JSON escaped slash", secret: "path/to/file.txt",
			text: `{"secret":"path\/to\/file.txt"}`, want: `{"secret":"[REDACTED]"}`},
		{name: "JSON surrogate pair", secret: "abcdefgh😀",
			text: `{"secret":"abcdefgh\ud83d\ude00"}`, want: `{"secret":"[REDACTED]"}`},
		{name: "invalid UTF-8 in percent q", secret: "abcdefgh\xff",
			text: "q " + strconv.Quote("abcdefgh\xff"), want: `q "[REDACTED]"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			freshDiagnosticSecrets(t)
			RegisterDiagnosticSecret(tc.secret)
			if got := RedactDiagnosticText(tc.text); got != tc.want {
				t.Fatalf("RedactDiagnosticText(%q) = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
	for _, secret := range []string{`abc"defgh123`, `abc\defgh123`, "abcdefgh\nijkl"} {
		t.Run("percent q of JSON/"+strconv.Quote(secret), func(t *testing.T) {
			freshDiagnosticSecrets(t)
			RegisterDiagnosticSecret(secret)
			text := "body " + strconv.Quote(jsonString(secret))
			want := "body " + strconv.Quote(jsonString("[REDACTED]"))
			if got := RedactDiagnosticText(text); got != want {
				t.Fatalf("RedactDiagnosticText(%q) = %q, want %q", text, got, want)
			}
		})
	}
	t.Run("three encoding layers", func(t *testing.T) {
		freshDiagnosticSecrets(t)
		const secret = `abc"defgh123`
		RegisterDiagnosticSecret(secret)
		text := strconv.Quote(strconv.Quote(jsonString(secret)))
		want := strconv.Quote(strconv.Quote(jsonString("[REDACTED]")))
		if got := RedactDiagnosticText(text); got != want {
			t.Fatalf("RedactDiagnosticText(%q) = %q, want %q", text, got, want)
		}
	})
}

// A secret in a query string, a form body or a URL path is percent-encoded.
func TestRedactDiagnosticTextDecodesPercentEncoding(t *testing.T) {
	for _, tc := range []struct{ name, secret, text, want string }{
		{name: "short secret in a form body", secret: "Zq7x9",
			text: "body=client_secret%3DZq7x9", want: "body=client_secret%3D[REDACTED]"},
		{name: "space and literal plus in a form body", secret: "a secret+value",
			text: "client_secret=a+secret%2Bvalue&grant_type=refresh_token", want: "client_secret=[REDACTED]&grant_type=refresh_token"},
		{name: "space in a form body without percent escapes", secret: "a secret value",
			text: "client_secret=a+secret+value", want: "client_secret=[REDACTED]"},
		{name: "space and literal plus in a nested form body", secret: "a secret+value",
			text: "body=client_secret%3Da%2Bsecret%252Bvalue", want: "body=client_secret%3D[REDACTED]"},
		{name: "encoded characters in a query", secret: "p@ss/w0rd+long",
			text: `Get "https://x/v1?key=p%40ss%2Fw0rd%2Blong": EOF`, want: `Get "https://x/v1?key=[REDACTED]": EOF`},
		{name: "lowercase hex in a path", secret: "a b/c?d#e-secret",
			text: "path /v1/a%20b%2fc%3fd%23e-secret/x", want: "path /v1/[REDACTED]/x"},
		{name: "encoded twice", secret: "p@ss/w0rd+long",
			text: "next=%3Fkey%3Dp%2540ss%252Fw0rd%252Blong", want: "next=%3Fkey%3D[REDACTED]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			freshDiagnosticSecrets(t)
			RegisterDiagnosticSecret(tc.secret)
			if got := RedactDiagnosticText(tc.text); got != tc.want {
				t.Fatalf("RedactDiagnosticText(%q) = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
	t.Run("percent signs that encode nothing", func(t *testing.T) {
		freshDiagnosticSecrets(t)
		RegisterDiagnosticSecret("abcdefgh123")
		const text = "100% done, 50%zz off, %"
		if got := RedactDiagnosticText(text); got != text {
			t.Fatalf("RedactDiagnosticText(%q) = %q, want it unchanged", text, got)
		}
	})
}

func TestDiagnosticEscapeByteBoundaries(t *testing.T) {
	for _, tc := range []struct {
		text string
		want []byte
	}{
		{text: `\x00`, want: []byte{0x00}},
		{text: `\x7f`, want: []byte{0x7f}},
		{text: `\x80`, want: []byte{0x80}},
		{text: `\xff`, want: []byte{0xff}},
	} {
		t.Run(tc.text, func(t *testing.T) {
			got, size, ok := diagnosticEscape(tc.text, false)
			if !ok || size != len(tc.text) || got != string(tc.want) {
				t.Fatalf("diagnosticEscape(%q) = %q, %d, %t; want %q, %d, true", tc.text, got, size, ok, string(tc.want), len(tc.text))
			}
		})
	}
	for _, text := range []string{`\x0`, `\xgg`} {
		if got, size, ok := diagnosticEscape(text, false); ok || got != "" || size != 0 {
			t.Errorf("diagnosticEscape(%q) = %q, %d, %t; want no escape", text, got, size, ok)
		}
	}
}

func TestDiagnosticCodeUnitBoundaries(t *testing.T) {
	for _, tc := range []struct {
		text       string
		low, high  uint64
		want       uint64
		wantDecode bool
	}{
		{text: "d7ff", low: 0xd800, high: 0xdbff},
		{text: "d800", low: 0xd800, high: 0xdbff, want: 0xd800, wantDecode: true},
		{text: "dbff", low: 0xd800, high: 0xdbff, want: 0xdbff, wantDecode: true},
		{text: "dc00", low: 0xd800, high: 0xdbff},
		{text: "dbff", low: 0xdc00, high: 0xdfff},
		{text: "dc00", low: 0xdc00, high: 0xdfff, want: 0xdc00, wantDecode: true},
		{text: "dfff", low: 0xdc00, high: 0xdfff, want: 0xdfff, wantDecode: true},
		{text: "e000", low: 0xdc00, high: 0xdfff},
		{text: "10000", low: 0, high: 0xffff},
	} {
		t.Run(tc.text, func(t *testing.T) {
			got, ok := diagnosticCodeUnit(tc.text, tc.low, tc.high)
			if ok != tc.wantDecode || uint64(got) != tc.want {
				t.Fatalf("diagnosticCodeUnit(%q, %#x, %#x) = %#x, %t; want %#x, %t", tc.text, tc.low, tc.high, uint64(got), ok, tc.want, tc.wantDecode)
			}
		})
	}
	for _, tc := range []struct{ text, want string }{
		{text: `\ud800\udc00`, want: "\U00010000"},
		{text: `\udbff\udfff`, want: "\U0010ffff"},
	} {
		if got, ok := diagnosticSurrogatePair(tc.text); !ok || got != tc.want {
			t.Errorf("diagnosticSurrogatePair(%q) = %q, %t; want %q, true", tc.text, got, ok, tc.want)
		}
	}
}

func TestRedactDiagnosticTextRedactsSecretsSplitByWhitespaceControls(t *testing.T) {
	freshDiagnosticSecrets(t)
	const secret = "abcdefghijklmnop"
	RegisterDiagnosticSecret(secret)
	for _, control := range []string{"\n", "\r\n", "\t", "\u0085"} {
		t.Run(strconv.Quote(control), func(t *testing.T) {
			text := "abcdefgh" + control + "ijklmnop"
			if got := RedactDiagnosticText(text); got != "[REDACTED]" {
				t.Errorf("RedactDiagnosticText(%q) = %q, want the secret redacted", text, got)
			}
		})
	}
	t.Run("secret CRLF removed from text", func(t *testing.T) {
		RegisterDiagnosticSecret("UVWXYZabcd\r\nEFGHijkl")
		const text = "token UVWXYZabcdEFGHijkl rejected"
		if got, want := RedactDiagnosticText(text), "token [REDACTED] rejected"; got != want {
			t.Errorf("RedactDiagnosticText(%q) = %q, want %q", text, got, want)
		}
	})
}

func TestRedactDiagnosticTextSecondFormRemovesOnlyWhitespaceControls(t *testing.T) {
	freshDiagnosticSecrets(t)
	const secret = "alpha beta-0123456789"
	RegisterDiagnosticSecret(secret)
	for _, tc := range []struct{ name, text, want string }{
		{name: "ordinary spaces without secret", text: "ordinary spaces stay unchanged", want: "ordinary spaces stay unchanged"},
		{name: "secret with a space", text: "before " + secret + " after", want: "before [REDACTED] after"},
		{name: "secret only as itself", text: "before alphabeta-0123456789 after", want: "before alphabeta-0123456789 after"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := RedactDiagnosticText(tc.text); got != tc.want {
				t.Errorf("RedactDiagnosticText(%q) = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
}

func TestRedactDiagnosticTextRejectsInvalidSurrogatePair(t *testing.T) {
	freshDiagnosticSecrets(t)
	RegisterDiagnosticSecret("abcdefgh�")
	for _, tc := range []struct{ name, text string }{
		{name: "two low surrogates", text: `json "abcdefgh\udc00\ude00" tail`},
		{name: "high surrogate followed by non-low", text: `json "abcdefgh\ud800\u0041" tail`},
		{name: "high surrogate followed by non-surrogate", text: `json "abcdefgh\ud800\ue000" tail`},
		{name: "non-high surrogate followed by low", text: `json "abcdefgh\u0041\udc00" tail`},
		{name: "U+D7FF followed by low surrogate", text: `json "abcdefgh\ud7ff\udc00" tail`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := RedactDiagnosticText(tc.text); got != tc.text {
				t.Errorf("RedactDiagnosticText(%q) = %q, want an invalid surrogate pair left unchanged", tc.text, got)
			}
		})
	}
}

func TestRedactDiagnosticTextLinearRemovedPrefix(t *testing.T) {
	if os.Getenv("K0RDENT_LINEAR_TIMING") == "" {
		t.Skip("K0RDENT_LINEAR_TIMING is not set; run timing checks via make test-linear")
	}
	freshDiagnosticSecrets(t)
	const secret = "supersecret-0123456789"
	RegisterDiagnosticSecret(secret)
	input := func(size int) string {
		return strings.Repeat("\x00", size/8) + secret + strings.Repeat("x", size-size/8-len(secret))
	}
	for _, measured := range measureDiagnosticLinearGrowth(t, input) {
		wantLen := measured.size - len(secret) + len("[REDACTED]")
		if len(measured.output) != wantLen || strings.Contains(measured.output, secret) || !strings.Contains(measured.output, "[REDACTED]") {
			t.Errorf("redacted output has length %d, want %d with one marker and no secret", len(measured.output), wantLen)
		}
	}
}

func TestRedactDiagnosticTextNestedEscapesLinear(t *testing.T) {
	if os.Getenv("K0RDENT_LINEAR_TIMING") == "" {
		t.Skip("K0RDENT_LINEAR_TIMING is not set; run timing checks via make test-linear")
	}
	freshDiagnosticSecrets(t)
	const secret = "supersecret-0123456789"
	RegisterDiagnosticSecret(secret)
	input := func(size int) string {
		const unit = `\\\\\\\"supersecret-0123456789\\\\\\\" `
		return strings.Repeat(unit, size/len(unit)+1)[:size]
	}
	measurements := measureDiagnosticLinearGrowth(t, input)
	if allocated := measurements[0].allocated; allocated > 128<<20 {
		t.Errorf("redaction allocated %d bytes, want at most %d", allocated, 128<<20)
	}
	for _, measured := range measurements {
		if strings.Contains(measured.output, secret) || !strings.Contains(measured.output, "[REDACTED]") {
			t.Errorf("nested escape output still contains the secret or has no redaction marker")
		}
	}
}

type diagnosticRedactionMeasurement struct {
	output    string
	size      int
	elapsed   time.Duration
	allocated uint64
}

func measureDiagnosticLinearGrowth(t *testing.T, input func(int) string) [2]diagnosticRedactionMeasurement {
	t.Helper()
	sizes := [2]int{256 << 10, 4 << 20}
	texts := [2]string{input(sizes[0]), input(sizes[1])}
	var measurements [2]diagnosticRedactionMeasurement
	for run := range 3 {
		for i, size := range sizes {
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			start := time.Now()
			got := RedactDiagnosticText(texts[i])
			elapsed := time.Since(start)
			runtime.ReadMemStats(&after)
			if run == 0 || elapsed < measurements[i].elapsed {
				measurements[i] = diagnosticRedactionMeasurement{
					output: got, size: size, elapsed: elapsed, allocated: after.TotalAlloc - before.TotalAlloc,
				}
			}
		}
	}
	for i, size := range sizes {
		t.Logf("best redaction of %d bytes took %s with %d bytes allocated",
			size, measurements[i].elapsed, measurements[i].allocated)
	}
	ratio := float64(measurements[1].elapsed) / float64(measurements[0].elapsed)
	t.Logf("4 MiB / 256 KiB redaction time ratio = %.2f", ratio)
	if ratio >= 48 {
		t.Errorf("redaction time grew by %.2fx from 256 KiB to 4 MiB, want under 48x", ratio)
	}
	return measurements
}

func TestRedactDiagnosticTextProperty(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	t.Cleanup(ResetDiagnosticSecrets)
	for i := range 2000 {
		ResetDiagnosticSecrets()
		secret := diagnosticPropertySecret(r)
		RegisterDiagnosticSecret(secret)
		planted := diagnosticPropertyPlant(t, r, secret)
		out := RedactDiagnosticText(planted.text)
		assertDiagnosticPropertyNoLeak(t, i, secret, planted, out)
	}
}

type diagnosticPropertyCase struct {
	text, prefix, suffix string
	opener, closer       string
	trailing             string
	encode               func(string) string
	raw                  bool
}

func assertDiagnosticPropertyNoLeak(t *testing.T, i int, secret string, planted diagnosticPropertyCase, out string) {
	t.Helper()
	assertDiagnosticPropertyEdgesAbsent(t, i, secret, planted, out)
	outputForms := diagnosticPropertyEncodedForms(out)
	secretRunes := []rune(secret)
	for start := 0; start+8 <= len(secretRunes); start++ {
		assertDiagnosticPropertyWindowAbsent(t, i, secret, planted.text, planted.prefix+planted.opener+planted.closer+planted.suffix, out, outputForms, string(secretRunes[start:start+8]))
	}
	if planted.raw {
		for start := max(0, len(secret)-4); start < len(secret); start++ {
			window := secret[start:] + planted.suffix[:1]
			assertDiagnosticPropertyWindowAbsent(t, i, secret, planted.text, planted.prefix+planted.opener+planted.closer+planted.suffix, out, outputForms, window)
		}
	}
}

func assertDiagnosticPropertyEdgesAbsent(t *testing.T, i int, secret string, planted diagnosticPropertyCase, out string) {
	t.Helper()
	surrounding := planted.prefix + planted.opener + planted.closer + planted.suffix
	edgesOut := strings.ReplaceAll(out, "[REDACTED]", "")
	secretRunes := []rune(secret)
	for width := 1; width <= 4 && width <= len(secretRunes); width++ {
		head := string(secretRunes[:width])
		encodedHead := planted.encode(head)
		headProbe := planted.opener + diagnosticPropertyContent(encodedHead, planted)
		if strings.Contains(edgesOut, headProbe) && !strings.Contains(surrounding, headProbe) {
			t.Fatalf("case %d leaves head %q from the secret visible: secret=%q text=%q out=%q",
				i, head, secret, planted.text, out)
		}
		tail := string(secretRunes[len(secretRunes)-width:]) + planted.trailing
		encodedTail := planted.encode(tail)
		tailProbe := diagnosticPropertyContent(encodedTail, planted) + planted.closer
		if strings.Contains(edgesOut, tailProbe) && !strings.Contains(surrounding, tailProbe) {
			t.Fatalf("case %d leaves tail %q from the secret visible: secret=%q text=%q out=%q",
				i, tail, secret, planted.text, out)
		}
	}
}

func TestRedactDiagnosticTextRegisteredSecretAgainstProse(t *testing.T) {
	freshDiagnosticSecrets(t)
	const secret = "abcdefgh ijklmnop"
	RegisterDiagnosticSecret(secret)
	for _, tc := range []struct{ name, text, want string }{
		{name: "Bearer", text: "Bearer " + secret + " rejected", want: "Bearer [REDACTED] rejected"},
		{name: "backslash", text: `\` + secret + " rejected", want: `\[REDACTED] rejected`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := RedactDiagnosticText(tc.text); got != tc.want {
				t.Errorf("RedactDiagnosticText(%q) = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
}

func TestRedactDiagnosticTextBearerShapedSecretAgainstProse(t *testing.T) {
	freshDiagnosticSecrets(t)
	secret := strings.Join([]string{"abcdefghijklmnop", "0123456789"}, "-")
	RegisterDiagnosticSecret(secret)
	for _, form := range diagnosticPropertyForms(t) {
		t.Run(form.name, func(t *testing.T) {
			opener, closer := diagnosticPropertyDelimiters(form.encode)
			planted := diagnosticPropertyCase{
				text:   "Bearer " + form.encode(secret) + " rejected",
				prefix: "Bearer ", suffix: " rejected", opener: opener, closer: closer,
				encode: form.encode, raw: form.raw,
			}
			out := RedactDiagnosticText(planted.text)
			assertDiagnosticPropertyNoLeak(t, 0, secret, planted, out)
		})
	}
}

func assertDiagnosticPropertyWindowAbsent(t *testing.T, i int, secret, text, surrounding, out string,
	outputForms map[string]string, window string,
) {
	t.Helper()
	surroundingForms := diagnosticPropertyEncodedForms(surrounding)
	for outputName, form := range outputForms {
		if strings.Contains(form, window) && !strings.Contains(surroundingForms[outputName], window) {
			t.Fatalf("case %d leaves %q from the secret visible in %s: secret=%q text=%q out=%q",
				i, window, outputName, secret, text, out)
		}
	}
	for probeName, probe := range diagnosticPropertyEncodedForms(window) {
		if strings.Contains(out, probe) && !strings.Contains(surrounding, probe) {
			t.Fatalf("case %d leaves %q from the secret visible through %s: secret=%q text=%q out=%q",
				i, window, probeName, secret, text, out)
		}
	}
}

func diagnosticPropertyContent(encoded string, planted diagnosticPropertyCase) string {
	return encoded[len(planted.opener) : len(encoded)-len(planted.closer)]
}

func diagnosticPropertyEncodedForms(value string) map[string]string {
	quoted := strconv.Quote(value)
	encoded, _ := json.Marshal(value)
	return map[string]string{
		"raw":           value,
		"strconv.Quote": quoted[1 : len(quoted)-1],
		"json.Marshal":  string(encoded[1 : len(encoded)-1]),
	}
}

func diagnosticPropertySecret(r *rand.Rand) string {
	const alphabet = `abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./+=é日\"`
	runes := []rune(alphabet)
	var b strings.Builder
	for range 8 + r.Intn(30) {
		b.WriteRune(runes[r.Intn(len(runes))])
	}
	return b.String()
}

func diagnosticPropertyPlant(t *testing.T, r *rand.Rand, secret string) diagnosticPropertyCase {
	t.Helper()
	noise := []string{"\x00", "\u200b", "\ufeff", "\u00ad", "\t", "\n", "\r\n", "\x1b"}
	prose := []string{"error: ", "the request failed ", "é", "日本", "\\", "\\\\", "\"", "Bearer ", `\"`, "x", " ", "\u2028"}
	var b strings.Builder
	trailing := ""
	for _, char := range secret {
		b.WriteRune(char)
		trailing = ""
		if r.Intn(4) == 0 {
			trailing = noise[r.Intn(len(noise))]
			b.WriteString(trailing)
		}
	}
	planted := b.String()
	encode, raw := diagnosticPropertyEncoding(t, r)
	text := encode(planted)
	opener, closer := diagnosticPropertyDelimiters(encode)
	prefix := diagnosticPropertyProse(r, prose)
	suffix := diagnosticPropertyProse(r, prose)
	return diagnosticPropertyCase{
		text: prefix + text + suffix, prefix: prefix, suffix: suffix,
		opener: opener, closer: closer, trailing: trailing, encode: encode, raw: raw,
	}
}

func diagnosticPropertyEncoding(t *testing.T, r *rand.Rand) (func(string) string, bool) {
	t.Helper()
	forms := diagnosticPropertyForms(t)
	form := forms[r.Intn(len(forms))]
	return form.encode, form.raw
}

func diagnosticPropertyDelimiters(encode func(string) string) (string, string) {
	empty, sample := encode(""), encode("x")
	openerLength := 0
	for openerLength < len(empty) && openerLength < len(sample) && empty[openerLength] == sample[openerLength] {
		openerLength++
	}
	return empty[:openerLength], empty[openerLength:]
}

type diagnosticPropertyForm struct {
	name   string
	encode func(string) string
	raw    bool
}

func diagnosticPropertyForms(t *testing.T) []diagnosticPropertyForm {
	t.Helper()
	jsonEncode := func(value string) string {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	return []diagnosticPropertyForm{
		{name: "raw", encode: func(value string) string { return value }, raw: true},
		{name: "quoted", encode: strconv.Quote},
		{name: "quoted ASCII", encode: func(value string) string { return fmt.Sprintf("%+q", value) }},
		{name: "JSON", encode: jsonEncode},
		{name: "nested JSON", encode: func(value string) string { return strconv.Quote(jsonEncode(value)) }},
		{name: "JSON escaped slash", encode: func(value string) string {
			return strings.ReplaceAll(jsonEncode(value), "/", `\/`)
		}},
	}
}

func diagnosticPropertyProse(r *rand.Rand, prose []string) string {
	var b strings.Builder
	for range 1 + r.Intn(5) {
		b.WriteString(prose[r.Intn(len(prose))])
	}
	return b.String()
}

func TestRedactDiagnosticTextRejectsUnsafeShortcuts(t *testing.T) {
	freshDiagnosticSecrets(t)
	RegisterDiagnosticSecret("        a")
	if got, want := RedactDiagnosticText("        a / alpha / a"), "        [REDACTED] / alpha / [REDACTED]"; got != want {
		t.Errorf("spaces plus one letter redacted to %q, want %q", got, want)
	}
	RegisterDiagnosticSecret("       \n")
	if got := RedactDiagnosticText("line one\nline two"); got != "line one\nline two" {
		t.Errorf("whitespace-only secret changed layout: %q", got)
	}
}

func TestRedactDiagnosticBearerRequiresAToken(t *testing.T) {
	const text = "the bearer token must survive; The bearer of this request; " +
		"Bearer abcdefghijklmno; Bearer abcdefghijklmnop"
	const want = "the bearer token must survive; The bearer of this request; " +
		"Bearer abcdefghijklmno; Bearer [REDACTED]"
	if got := RedactDiagnosticBearer(text); got != want {
		t.Fatalf("RedactDiagnosticBearer() = %q, want %q", got, want)
	}
}

func TestAPIErrorWithMessage(t *testing.T) {
	const message = "response identifies the wrong scope"
	const raw = `{"error":{"code":409,"message":"server message","reason":"CONFLICT_STATE","requestId":"scope-1"}}`
	failure := NewAPIErrorWithMessage(response(http.StatusConflict, raw, nil), []byte(raw), "read", message)
	if failure.Message != message || failure.Operation != "read" || failure.RequestID != "scope-1" ||
		failure.Envelope != EnvelopeContract || failure.Reason != "CONFLICT_STATE" || string(failure.Body) != raw {
		t.Fatalf("scoped API error lost its response metadata: %+v", *failure)
	}

	failure = NewAPIErrorWithMessage(response(http.StatusOK, raw, nil), []byte(raw), "read", message)
	if failure.Message != message || len(failure.Body) != 0 {
		t.Fatalf("failed validation retained a success body: %+v", *failure)
	}
}

func TestEndpointPathIsHiddenWithoutItsHost(t *testing.T) {
	freshDiagnosticSecrets(t)
	if _, err := New("https://h.example/gate%2Dway/x", WithBearerToken("made-up-bearer")); err != nil {
		t.Fatal(err)
	}
	for text, want := range map[string]string{
		"GET /gate%2Dway/x/v1/regions":        "GET /[REDACTED]/v1/regions",
		`"/gate-way/x/v1/a /gate-way/x/v1/b"`: `"/[REDACTED]/v1/a /[REDACTED]/v1/b"`,
		"GET /v1/regions":                     "GET /v1/regions",
		"b/gate-way/x/v1/regions":             "b/gate-way/x/v1/regions",
		"see /gate-way/x/docs":                "see /gate-way/x/docs",
	} {
		if got := RedactDiagnosticText(text); got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
	}
}

func TestEndpointPathIsHiddenInRequestErrors(t *testing.T) {
	for name, tc := range map[string]struct{ endpoint, sent, shown string }{
		"path":              {"https://h.example/made-up", "https://h.example/made-up/v1/regions", "https://h.example/[REDACTED]/v1/regions"},
		"trailing slash":    {"https://h.example/a/made-up/", "https://h.example/a/made-up/v1/regions", "https://h.example/[REDACTED]/v1/regions"},
		"escaped":           {"https://h.example/x/../made%2Dup%2F1", "https://h.example/made%2Dup%2F1/v1/regions", "https://h.example/[REDACTED]/v1/regions"},
		"no path":           {"https://h.example/", "https://h.example/v1/regions", "https://h.example/v1/regions"},
		"another host":      {"https://h.example/api", "https://other.example/api/v1/regions", "https://other.example/api/v1/regions"},
		"longer first name": {"https://h.example/api", "https://h.example/apiary/v1", "https://h.example/apiary/v1"},
	} {
		t.Run(name, func(t *testing.T) {
			freshDiagnosticSecrets(t)
			if _, err := New(tc.endpoint, WithBearerToken("made-up-bearer")); err != nil {
				t.Fatal(err)
			}
			text := func(u string) string {
				return (&url.Error{Op: "Get", URL: u, Err: io.EOF}).Error() + ", the api answered /api/v1"
			}
			if got := RedactDiagnosticText(text(tc.sent)); got != text(tc.shown) {
				t.Errorf("got  %s\nwant %s", got, text(tc.shown))
			}
			sent, err := url.Parse(tc.sent)
			if err != nil {
				t.Fatal(err)
			}
			shown, err := url.Parse(tc.shown)
			if err != nil {
				t.Fatal(err)
			}
			if got := RequestPathWithoutEndpoint(sent); got != shown.Path {
				t.Errorf("logged path = %s, want %s", got, shown.Path)
			}
		})
	}
}

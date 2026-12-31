package k0rdent

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

var requestIDHeaders = []string{"X-Kong-Request-Id", "X-Request-Id"}

// Envelope names the error body shape a response used. It decides which fields
// of an APIError are filled and whether the error counts as a service error.
type Envelope string

const (
	// EnvelopeContract is the documented `{error: {...}}` shape.
	EnvelopeContract Envelope = "contract"
	// EnvelopeGateway is the gateway's undocumented bare `{"message": "..."}`.
	EnvelopeGateway Envelope = "gateway"
	// EnvelopeOAuth is a token endpoint error with a recognized OAuth code.
	EnvelopeOAuth Envelope = "oauth"
	// EnvelopeNone means the body was empty or did not match a known shape.
	EnvelopeNone Envelope = "none"
)

// ErrTokenMint marks a mint or grant failure. A context that ends before minting stays a caller error.
var ErrTokenMint = errors.New("mint access token")

// ErrNotFound matches a missing resource reported by the API service.
var ErrNotFound = errors.New("resource not found")

// ErrAttemptTimeout matches an elapsed SDK HTTP attempt budget. A caller
// deadline is still reported as context.DeadlineExceeded.
var ErrAttemptTimeout = errors.New("HTTP attempt timed out")

// APIError preserves the response status and any underlying request failure. Details retain their original fields.
type APIError struct {
	// StatusCode is the HTTP status code, or zero without a response.
	StatusCode int
	Status     string

	Envelope Envelope

	Code int
	// Message is the server's message or a problem found while checking the response.
	Message string
	// Reason comes from error.reason or from an OAuth error code.
	Reason  string
	Details []map[string]any

	// RequestID prefers error.requestId and falls back to the headers.
	RequestID string

	// Attempt identifies the provider request that received this response.
	Attempt RequestAttempt

	// LastIncompleteAttempt records a later send of the same operation when
	// a retry failed without a complete answer. Zero means no such send is known.
	LastIncompleteAttempt uint64

	// Header is the response header set. Refused redirects omit Location.
	Header http.Header
	// Operation identifies the generated call even when it received no response.
	Operation string
	// Body is the undecoded error response body. Bodies from 2xx responses and
	// recognized OAuth errors are omitted to keep credentials out of diagnostics.
	Body []byte

	cause error
}

// CheckResponse reports unsuccessful HTTP responses. Call it with the response and body from HTTPResult.
func CheckResponse(resp *http.Response, body []byte) error {
	if resp == nil {
		return nil
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return NewAPIError(resp, body)
}

// NewAPIError always returns an error, including when response metadata is missing.
func NewAPIError(resp *http.Response, body []byte) *APIError {
	return NewAPIErrorForOperation(resp, body, "")
}

// NewAPIErrorForOperation uses the call's operation even when an injected
// transport leaves the response's Request field unset.
func NewAPIErrorForOperation(resp *http.Response, body []byte, operation string) *APIError {
	e := &APIError{Operation: operation}
	if resp != nil {
		e.StatusCode = resp.StatusCode
		e.Status = resp.Status
		e.Header = resp.Header
		e.Attempt = RequestAttemptFrom(resp.Request)
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			body = nil
		}
		if e.Operation == "" && resp.Request != nil {
			e.Operation, _ = OperationIDFromContext(resp.Request.Context())
		}
	}
	e.Body = body
	e.Envelope = e.decode(body)
	if e.RequestID == "" {
		e.RequestID = RequestIDFromHeader(e.Header)
	}
	return e
}

// NewAPIErrorWithMessage reports a client-detected response problem while keeping
// the metadata and any body permitted by NewAPIErrorForOperation.
func NewAPIErrorWithMessage(resp *http.Response, body []byte, operation, message string) *APIError {
	failure := NewAPIErrorForOperation(resp, body, operation)
	failure.Message = message
	return failure
}

// NewRequestError wraps a failure that produced no response, such as an encode
// error, and reports the operation it belonged to.
func NewRequestError(operation string, cause error) *APIError {
	return &APIError{Operation: operation, Envelope: EnvelopeNone, cause: cause}
}

// Unwrap returns the underlying failure, if any, so errors.Is and errors.As can
// reach it.
func (e *APIError) Unwrap() error { return e.cause }

func (e *APIError) decode(body []byte) Envelope {
	if len(body) == 0 {
		return EnvelopeNone
	}

	// encoding/json does not enforce required fields. The contract envelope
	// is present only if it carried at least one of its defined values.
	var contract Error
	inner := &contract.Error
	if err := json.Unmarshal(body, &contract); err == nil &&
		(inner.Code != 0 || inner.Message != "" || inner.Reason != nil ||
			inner.RequestId != nil || inner.Details != nil) {
		e.Code, e.Message = inner.Code, inner.Message
		if inner.Reason != nil {
			e.Reason = *inner.Reason
		}
		if inner.RequestId != nil {
			e.RequestID = *inner.RequestId
		}
		if inner.Details != nil {
			e.Details = detailMaps(*inner.Details)
		}
		return EnvelopeContract
	}

	return e.decodeLooseError(body)
}

func (e *APIError) decodeLooseError(body []byte) Envelope {
	var loose map[string]any
	if err := json.Unmarshal(body, &loose); err != nil {
		return EnvelopeNone
	}
	code, ok := loose["error"].(string)
	if ok && e.Operation == mintTokenOperation && e.StatusCode >= 400 && isOAuthTokenErrorCode(code) &&
		IsJSONMediaType(e.Header.Get("Content-Type")) {
		e.Reason = code
		e.Body = nil
		return EnvelopeOAuth
	}
	message, ok := loose["message"].(string)
	if !ok || message == "" {
		return EnvelopeNone
	}
	e.Message = message
	if id, ok := loose["requestId"].(string); ok {
		e.RequestID = id
	}
	return EnvelopeGateway
}

func isOAuthTokenErrorCode(code string) bool {
	switch code {
	case "invalid_request", "invalid_client", "invalid_grant", "unauthorized_client", "unsupported_grant_type", "invalid_scope",
		"temporarily_unavailable", "server_error":
		return true
	default:
		return false
	}
}

func detailMaps(details []ErrorDetail) []map[string]any {
	out := make([]map[string]any, len(details))
	for i, d := range details {
		out[i] = map[string]any{}
		raw, err := json.Marshal(d)
		if err != nil {
			continue
		}
		m := map[string]any{}
		if err := json.Unmarshal(raw, &m); err == nil {
			out[i] = m
		}
	}
	return out
}

// RequestIDFromHeader returns the first request ID the gateway or the API set,
// or an empty string when neither header is present.
func RequestIDFromHeader(h http.Header) string {
	for _, name := range requestIDHeaders {
		if v := h.Get(name); v != "" {
			return v
		}
	}
	return ""
}

// DetailReasons lists the non-empty reasons of the decoded error details, in
// their original order.
func (e *APIError) DetailReasons() []string {
	var out []string
	for _, d := range e.Details {
		if r, ok := d["reason"].(string); ok && r != "" {
			out = append(out, r)
		}
	}
	return out
}

// StructuredDetails returns the service's error details with their modeled
// metadata. Gateway and transport errors have no structured details.
func (e *APIError) StructuredDetails() []ErrorDetail {
	if e == nil || !e.FromService() {
		return nil
	}
	var contract Error
	if err := json.Unmarshal(e.Body, &contract); err != nil || contract.Error.Details == nil {
		return nil
	}
	return *contract.Error.Details
}

const (
	quotaExceededReason                = "QUOTA_EXCEEDED"
	quotaAcknowledgementRequiredReason = "QUOTA_ENFORCEMENT_ACKNOWLEDGEMENT_REQUIRED"
)

// AsQuotaRefusal returns the metadata of a quota-exceeded detail when its
// required fields are present and its counts are valid.
func (d ErrorDetail) AsQuotaRefusal() (QuotaRefusal, bool) {
	if d.Metadata == nil || d.Reason == nil || *d.Reason != quotaExceededReason {
		return QuotaRefusal{}, false
	}
	var wire struct {
		QuotaRefusal
		Dimension  *string                `json:"dimension"`
		Requested  *int32                 `json:"requested"`
		Admissible *int32                 `json:"admissible"`
		Scopes     *quotaRefusalScopeList `json:"scopes"`
	}
	if err := json.Unmarshal(d.Metadata.union, &wire); err != nil || wire.Dimension == nil ||
		!validQuotaCount(wire.Requested) || !validQuotaCount(wire.Admissible) {
		return QuotaRefusal{}, false
	}
	refusal := wire.QuotaRefusal
	refusal.Dimension = *wire.Dimension
	refusal.Requested = *wire.Requested
	refusal.Admissible = *wire.Admissible
	refusal.Scopes = (*[]QuotaRefusalScope)(wire.Scopes)
	return refusal, true
}

// AsQuotaEnforcementAcknowledgement returns the metadata of a detail that
// requires acknowledgement when the dimension, count and report are present.
func (d ErrorDetail) AsQuotaEnforcementAcknowledgement() (QuotaEnforcementAcknowledgement, bool) {
	if d.Metadata == nil || d.Reason == nil || *d.Reason != quotaAcknowledgementRequiredReason {
		return QuotaEnforcementAcknowledgement{}, false
	}
	var wire struct {
		Dimension     *string `json:"dimension"`
		BlockedScopes *int64  `json:"blockedScopes"`
		Report        *string `json:"report"`
	}
	if err := json.Unmarshal(d.Metadata.union, &wire); err != nil || wire.Dimension == nil ||
		!validQuotaCount(wire.BlockedScopes) || wire.Report == nil {
		return QuotaEnforcementAcknowledgement{}, false
	}
	return QuotaEnforcementAcknowledgement{
		Dimension:     *wire.Dimension,
		BlockedScopes: *wire.BlockedScopes,
		Report:        *wire.Report,
	}, true
}

type quotaRefusalScopeList []QuotaRefusalScope

// UnmarshalJSON rejects a scope list whose entries lack a field or report a
// negative count.
func (s *quotaRefusalScopeList) UnmarshalJSON(data []byte) error {
	var wire []struct {
		Scope    *QuotaRefusalScopeScope `json:"scope"`
		TargetID *string                 `json:"targetId"`
		Limit    *int32                  `json:"limit"`
		Used     *int32                  `json:"used"`
		Headroom *int32                  `json:"headroom"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	scopes := make(quotaRefusalScopeList, len(wire))
	for i, item := range wire {
		if item.Scope == nil || item.TargetID == nil || !validQuotaCount(item.Limit) ||
			!validQuotaCount(item.Used) || !validQuotaCount(item.Headroom) {
			return fmt.Errorf("quota scope %d has missing fields or invalid counts", i)
		}
		scopes[i] = QuotaRefusalScope{
			Scope:    *item.Scope,
			TargetId: *item.TargetID,
			Limit:    *item.Limit,
			Used:     *item.Used,
			Headroom: *item.Headroom,
		}
	}
	*s = scopes
	return nil
}

func validQuotaCount[T int32 | int64](count *T) bool { return count != nil && *count >= 0 }

// AsFreeFormMetadata returns the metadata of a detail that is neither a quota
// refusal nor a quota acknowledgement. A false result means the metadata is
// missing, unreadable, or belongs to one of those quota reasons.
func (d ErrorDetail) AsFreeFormMetadata() (ErrorDetailFreeFormMetadata, bool) {
	if d.Metadata == nil || d.Reason != nil && (*d.Reason == quotaExceededReason || *d.Reason == quotaAcknowledgementRequiredReason) {
		return nil, false
	}
	metadata, err := d.Metadata.AsErrorDetailFreeFormMetadata()
	return metadata, err == nil && metadata != nil
}

// FromService distinguishes a service error from a gateway denial or unreadable body.
func (e *APIError) FromService() bool {
	return e.Envelope == EnvelopeContract
}

// IsServiceNotFound reports whether the API service answered 404 with a
// recognized contract error body.
func (e *APIError) IsServiceNotFound() bool {
	return e != nil && e.StatusCode == http.StatusNotFound && e.FromService()
}

// Is matches ErrNotFound for a resource response. A token mint may also
// return a service 404, which callers inspect through ErrTokenMint.
// A token 404 never matches ErrNotFound.
func (e *APIError) Is(target error) bool {
	return target == ErrNotFound && e.IsServiceNotFound() && e.Operation != mintTokenOperation
}

// HasReason reports whether the error code or any detail reason equals reason.
func (e *APIError) HasReason(reason string) bool {
	if e.Reason == reason {
		return true
	}
	for _, r := range e.DetailReasons() {
		if r == reason {
			return true
		}
	}
	return false
}

// Error formats the status, message, reason and request ID. A request failure
// is reported from its underlying cause.
func (e *APIError) Error() string {
	return e.format(true)
}

// ErrorWithoutRequestID formats the error without its request ID, for messages
// that should not change between attempts.
func (e *APIError) ErrorWithoutRequestID() string {
	return e.format(false)
}

func (e *APIError) format(withRequestID bool) string {
	if _, decoding := e.cause.(*ResponseDecodeError); e.cause != nil && !decoding {
		return e.formatCause(withRequestID)
	}
	var b strings.Builder
	if e.Status != "" {
		b.WriteString(e.Status)
	} else {
		fmt.Fprintf(&b, "%d", e.StatusCode)
	}
	if e.Message != "" {
		b.WriteString(": ")
		b.WriteString(e.Message)
	}

	var notes []string
	if e.Reason != "" {
		notes = append(notes, "reason "+e.Reason)
	}
	if rs := e.DetailReasons(); len(rs) > 0 {
		notes = append(notes, "detail reasons "+strings.Join(rs, ","))
	}
	if withRequestID && e.RequestID != "" {
		notes = append(notes, "requestId "+e.RequestID)
	}
	if e.Envelope == EnvelopeNone && e.Message == "" {
		notes = append(notes, "no decodable error body")
	}
	if len(notes) > 0 {
		b.WriteString(" (")
		b.WriteString(strings.Join(notes, "; "))
		b.WriteString(")")
	}
	return b.String()
}

func (e *APIError) formatCause(withRequestID bool) string {
	message := e.cause.Error()
	if e.Operation != "" {
		message = e.Operation + ": " + message
	}
	if withRequestID && e.RequestID != "" {
		message += fmt.Sprintf(" (requestId %q)", e.RequestID)
	}
	return message
}

var (
	diagnosticSecretsMu sync.RWMutex
	diagnosticSecrets   = map[string]registeredSecret{}
	// endpointBases holds each configured base URL that has a path, with a
	// trailing slash. A gateway's path can carry a token.
	endpointBases = map[string]url.URL{}
)

var diagnosticBearerValue = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/-]{16,}`)

// ResetDiagnosticSecrets clears the credentials used to redact diagnostic text.
func ResetDiagnosticSecrets() {
	diagnosticSecretsMu.Lock()
	diagnosticSecrets = map[string]registeredSecret{}
	endpointBases = map[string]url.URL{}
	diagnosticSecretsMu.Unlock()
}

// registerEndpointPath hides the endpoint's own path in the URLs of request
// errors. The host and the API route after the path stay readable.
func registerEndpointPath(endpoint *url.URL) {
	// Resolve the base the way the generated client resolves its routes.
	server := endpoint.String()
	if !strings.HasSuffix(server, "/") {
		server += "/"
	}
	parsed, err := url.Parse(server)
	if err != nil {
		return
	}
	base := parsed.ResolveReference(&url.URL{Path: "./"})
	if strings.Trim(base.Path, "/") == "" {
		return
	}
	diagnosticSecretsMu.Lock()
	endpointBases[base.String()] = *base
	diagnosticSecretsMu.Unlock()
}

// endpointPathRanges finds the endpoint path in every request URL in text, and
// in front of an API route that stands without its host.
func endpointPathRanges(text string) []diagnosticRange {
	diagnosticSecretsMu.RLock()
	defer diagnosticSecretsMu.RUnlock()
	var ranges []diagnosticRange
	for base, parsed := range endpointBases {
		pathStart := len(base) - len(parsed.EscapedPath())
		for from := 0; ; {
			at := strings.Index(text[from:], base)
			if at < 0 {
				break
			}
			from += at
			// Leave the slashes on both sides of the path.
			ranges = append(ranges, diagnosticRange{start: from + pathStart + 1, end: from + len(base) - 1})
			from += len(base)
		}
		for _, path := range []string{parsed.EscapedPath(), parsed.Path} {
			ranges = appendBarePathRanges(ranges, text, path)
		}
	}
	return ranges
}

// appendBarePathRanges finds path where it starts a path and an API route
// follows it. Other text can hold a short path such as /api/ by chance.
func appendBarePathRanges(ranges []diagnosticRange, text, path string) []diagnosticRange {
	for from := 0; ; {
		at := strings.Index(text[from:], path+"v1/")
		if at < 0 {
			return ranges
		}
		at += from
		from = at + len(path)
		if at > 0 && strings.ContainsRune("/%._~-", rune(text[at-1])) || at > 0 && isASCIIAlphanumeric(text[at-1]) {
			continue
		}
		ranges = append(ranges, diagnosticRange{start: at + 1, end: from - 1})
	}
}

func isASCIIAlphanumeric(b byte) bool {
	return '0' <= b && b <= '9' || 'a' <= b|0x20 && b|0x20 <= 'z'
}

// RequestPathWithoutEndpoint returns the request's path with the endpoint's own
// path hidden, for a log line.
func RequestPathWithoutEndpoint(request *url.URL) string {
	diagnosticSecretsMu.RLock()
	defer diagnosticSecretsMu.RUnlock()
	longest := ""
	for _, base := range endpointBases {
		if base.Scheme == request.Scheme && base.Host == request.Host &&
			strings.HasPrefix(request.Path, base.Path) && len(base.Path) > len(longest) {
			longest = base.Path
		}
	}
	if longest == "" {
		return request.Path
	}
	return "/[REDACTED]/" + request.Path[len(longest):]
}

// RegisterDiagnosticSecret remembers a credential and the forms an error can
// carry after an HTTP header or an inner diagnostic helper has normalized it.
func RegisterDiagnosticSecret(secret string) {
	if strings.TrimSpace(secret) == "" {
		return
	}
	diagnosticSecretsMu.Lock()
	defer diagnosticSecretsMu.Unlock()
	entry, held := diagnosticSecrets[secret]
	if !held {
		entry.secret = diagnosticSecret{text: secret, forms: [2]string{
			normalizeDiagnosticSecretForm(secret, false),
			normalizeDiagnosticSecretForm(secret, true),
		}}
	}
	entry.count++
	diagnosticSecrets[secret] = entry
}

// UnregisterDiagnosticSecret releases one registration while preserving any others.
func UnregisterDiagnosticSecret(secret string) {
	diagnosticSecretsMu.Lock()
	if entry := diagnosticSecrets[secret]; entry.count <= 1 {
		delete(diagnosticSecrets, secret)
	} else {
		entry.count--
		diagnosticSecrets[secret] = entry
	}
	diagnosticSecretsMu.Unlock()
}

func usableDiagnosticSecret(secret string) bool {
	return strings.TrimSpace(secret) != ""
}

// diagnosticSecret holds a secret and its normalized forms, without and with
// whitespace controls removed. Each redaction compares every form.
type diagnosticSecret struct {
	text  string
	forms [2]string
}

type registeredSecret struct {
	secret diagnosticSecret
	count  int
}

type diagnosticRange struct {
	start, end int
}

type normalizedDiagnostic struct {
	text    string
	starts  []int
	ends    []int
	builder *strings.Builder
}

const maxDiagnosticUnescapeLayers = 3

// RedactDiagnosticText hides every registered secret and bearer credential in text.
func RedactDiagnosticText(text string) string {
	diagnosticSecretsMu.RLock()
	secrets := make([]diagnosticSecret, 0, len(diagnosticSecrets))
	for _, entry := range diagnosticSecrets {
		secrets = append(secrets, entry.secret)
	}
	diagnosticSecretsMu.RUnlock()
	ranges := endpointPathRanges(text)
	for _, secret := range secrets {
		if !usableDiagnosticSecret(secret.forms[0]) {
			ranges = appendDiagnosticMatches(ranges, text, secret.text, nil)
		}
	}
	layer := identityDiagnostic(text)
	scratch := newNormalizedDiagnostic(len(text))
	ranges = scanDiagnosticLayers(layer, secrets, &scratch, ranges, maxDiagnosticUnescapeLayers)
	if joined, cut := withoutOperationIDs(layer); cut {
		ranges = scanDiagnosticLayers(joined, secrets, &scratch, ranges, maxDiagnosticUnescapeLayers)
	}
	return RedactDiagnosticBearer(replaceDiagnosticRanges(text, ranges))
}

var diagnosticOperationID = regexp.MustCompile(`\n\nOperation id: [A-Za-z0-9-]+ \(attempt [0-9]+\)`)

// withoutOperationIDs drops the provider's own operation id lines. One can
// stand between two parts of an answer that together hold a secret.
func withoutOperationIDs(layer normalizedDiagnostic) (normalizedDiagnostic, bool) {
	lines := diagnosticOperationID.FindAllStringIndex(layer.text, -1)
	if len(lines) == 0 {
		return layer, false
	}
	out := newNormalizedDiagnostic(len(layer.text))
	keep := func(from, to int) {
		out.builder.WriteString(layer.text[from:to])
		out.starts = append(out.starts, layer.starts[from:to]...)
		out.ends = append(out.ends, layer.ends[from:to]...)
	}
	from := 0
	for _, line := range lines {
		keep(from, line[0])
		from = line[1]
	}
	keep(from, len(layer.text))
	out.text = out.builder.String()
	return out, true
}

type diagnosticCodec uint8

const (
	diagnosticPercent diagnosticCodec = 1 << iota
	diagnosticQuoted
	diagnosticSpace
)

// Scan each applicable decoding order. An outer quoting layer can contain
// literal percent escapes, and a percent layer can contain literal backslash
// escapes. Keep each interpretation until it can be checked against the secret.
func scanDiagnosticLayers(layer normalizedDiagnostic, secrets []diagnosticSecret,
	scratch *normalizedDiagnostic, ranges []diagnosticRange, remaining int,
) []diagnosticRange {
	ranges = appendDiagnosticLayerMatches(ranges, layer, secrets, scratch)
	if remaining == 0 || !strings.ContainsAny(layer.text, `\%+`) {
		return ranges
	}
	var seen []string
	decoded := newNormalizedDiagnostic(len(layer.text))
	for _, codec := range diagnosticCodecs(layer.text) {
		unescapeDiagnosticLayer(layer, &decoded, codec)
		if decoded.text == layer.text || slices.Contains(seen, decoded.text) {
			continue
		}
		seen = append(seen, decoded.text)
		ranges = scanDiagnosticLayers(decoded, secrets, scratch, ranges, remaining-1)
	}
	return ranges
}

func diagnosticCodecs(text string) []diagnosticCodec {
	var codecs []diagnosticCodec
	percent, quoted, plus := strings.Contains(text, "%"), strings.Contains(text, "\\"), strings.Contains(text, "+")
	if percent {
		codecs = append(codecs, diagnosticPercent)
	}
	if quoted {
		codecs = append(codecs, diagnosticQuoted)
	}
	if percent && quoted {
		codecs = append(codecs, diagnosticPercent|diagnosticQuoted)
	}
	if plus {
		codecs = append(codecs, diagnosticPercent|diagnosticSpace)
		if quoted {
			codecs = append(codecs, diagnosticPercent|diagnosticQuoted|diagnosticSpace)
		}
	}
	return codecs
}

func appendDiagnosticLayerMatches(ranges []diagnosticRange, layer normalizedDiagnostic,
	secrets []diagnosticSecret, scratch *normalizedDiagnostic,
) []diagnosticRange {
	for removeWhitespaceControls := range 2 {
		normalizeDiagnosticLayer(layer, removeWhitespaceControls == 1, scratch)
		normalized := *scratch
		for _, secret := range secrets {
			ranges = appendDiagnosticMatches(ranges, normalized.text, secret.forms[removeWhitespaceControls], normalized.originalRange)
		}
	}
	return ranges
}

func appendDiagnosticMatches(ranges []diagnosticRange, text, secret string,
	original func(int, int) diagnosticRange,
) []diagnosticRange {
	if secret == "" {
		return ranges
	}
	wholeToken := utf8.RuneCountInString(secret) < 8
	for offset := 0; offset <= len(text)-len(secret); {
		found := strings.Index(text[offset:], secret)
		if found < 0 {
			break
		}
		start := offset + found
		end := start + len(secret)
		if !wholeToken || diagnosticTokenBoundaries(text, start, end) {
			if original != nil {
				ranges = append(ranges, original(start, end))
			} else {
				ranges = append(ranges, diagnosticRange{start: start, end: end})
			}
		}
		offset = start + 1
	}
	return ranges
}

func diagnosticTokenBoundaries(text string, start, end int) bool {
	if start > 0 {
		r, size := utf8.DecodeLastRuneInString(text[:start])
		if diagnosticWordRune(r) || diagnosticIntrawordApostrophe(text, start-size) {
			return false
		}
	}
	if end < len(text) {
		r, _ := utf8.DecodeRuneInString(text[end:])
		if diagnosticWordRune(r) || diagnosticIntrawordApostrophe(text, end) {
			return false
		}
	}
	return true
}

func diagnosticWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func diagnosticIntrawordApostrophe(text string, offset int) bool {
	if offset < 0 || offset >= len(text) {
		return false
	}
	r, size := utf8.DecodeRuneInString(text[offset:])
	if r != '\'' && r != '’' || offset == 0 || offset+size == len(text) {
		return false
	}
	before, _ := utf8.DecodeLastRuneInString(text[:offset])
	after, _ := utf8.DecodeRuneInString(text[offset+size:])
	return diagnosticWordRune(before) && diagnosticWordRune(after)
}

func replaceDiagnosticRanges(text string, ranges []diagnosticRange) string {
	if len(ranges) == 0 {
		return text
	}
	slices.SortFunc(ranges, func(a, b diagnosticRange) int {
		if a.start != b.start {
			return a.start - b.start
		}
		return b.end - a.end
	})
	merged := ranges[:0]
	for _, next := range ranges {
		if len(merged) > 0 && next.start <= merged[len(merged)-1].end {
			if next.end > merged[len(merged)-1].end {
				merged[len(merged)-1].end = next.end
			}
			continue
		}
		merged = append(merged, next)
	}
	var out strings.Builder
	position := 0
	for _, next := range merged {
		out.WriteString(text[position:next.start])
		out.WriteString("[REDACTED]")
		position = next.end
	}
	out.WriteString(text[position:])
	return out.String()
}

func normalizeDiagnosticSecretForm(text string, removeWhitespaceControls bool) string {
	normalized := normalizeDiagnosticText(text, removeWhitespaceControls)
	return strings.TrimSpace(normalized.text)
}

func newNormalizedDiagnostic(size int) normalizedDiagnostic {
	out := normalizedDiagnostic{
		starts:  make([]int, 0, size),
		ends:    make([]int, 0, size),
		builder: &strings.Builder{},
	}
	out.builder.Grow(size)
	return out
}

func (n *normalizedDiagnostic) reset(size int) {
	n.text = ""
	n.starts = n.starts[:0]
	n.ends = n.ends[:0]
	n.builder.Reset()
	n.builder.Grow(size)
}

func identityDiagnostic(text string) normalizedDiagnostic {
	out := newNormalizedDiagnostic(len(text))
	out.text = text
	out.starts = out.starts[:len(text)]
	out.ends = out.ends[:len(text)]
	for i := range len(text) {
		out.starts[i] = i
		out.ends[i] = i + 1
	}
	return out
}

func normalizeDiagnosticLayer(layer normalizedDiagnostic, removeWhitespaceControls bool, out *normalizedDiagnostic) {
	normalizeDiagnosticTextInto(layer.text, removeWhitespaceControls, out)
	composeDiagnosticMapping(layer, out)
}

func normalizeDiagnosticText(text string, removeWhitespaceControls bool) normalizedDiagnostic {
	out := newNormalizedDiagnostic(len(text))
	normalizeDiagnosticTextInto(text, removeWhitespaceControls, &out)
	return out
}

func normalizeDiagnosticTextInto(text string, removeWhitespaceControls bool, out *normalizedDiagnostic) {
	out.reset(len(text))
	lastSpace := false
	for offset := 0; offset < len(text); {
		start := offset
		r, size := utf8.DecodeRuneInString(text[offset:])
		offset += size
		if removeWhitespaceControls && unicode.IsSpace(r) && unicode.IsControl(r) {
			continue
		}
		if unicode.IsSpace(r) {
			r = ' '
		} else if unicode.In(r, unicode.Cc, unicode.Cf) {
			continue
		}
		if r == ' ' {
			if lastSpace {
				out.ends[len(out.ends)-1] = offset
				continue
			}
			lastSpace = true
		} else {
			lastSpace = false
		}
		token := string(r)
		appendDiagnosticBytes(out.builder, &out.starts, &out.ends, token, start, offset)
	}
	out.text = out.builder.String()
}

func unescapeDiagnosticLayer(layer normalizedDiagnostic, out *normalizedDiagnostic, codec diagnosticCodec) {
	unescapeDiagnosticInto(layer.text, out, codec)
	composeDiagnosticMapping(layer, out)
}

func unescapeDiagnosticInto(text string, out *normalizedDiagnostic, codec diagnosticCodec) {
	out.reset(len(text))
	for offset := 0; offset < len(text); {
		start := offset
		if token, size, ok := decodeDiagnosticEscape(text[offset:], codec); ok {
			offset += size
			appendDiagnosticBytes(out.builder, &out.starts, &out.ends, token, start, offset)
			continue
		}
		_, size := utf8.DecodeRuneInString(text[offset:])
		offset += size
		appendDiagnosticBytes(out.builder, &out.starts, &out.ends, text[start:offset], start, offset)
	}
	out.text = out.builder.String()
}

func decodeDiagnosticEscape(text string, codec diagnosticCodec) (string, int, bool) {
	switch {
	case codec&diagnosticPercent != 0 && codec&diagnosticQuoted != 0:
		return diagnosticEscape(text, codec&diagnosticSpace != 0)
	case codec&diagnosticSpace != 0 && text[0] == '+':
		return " ", 1, true
	case codec&diagnosticPercent != 0 && len(text) >= 3 && text[0] == '%':
		return diagnosticHexByte(text[1:3], 3)
	case codec&diagnosticQuoted != 0:
		return diagnosticQuoteEscape(text)
	}
	return "", 0, false
}

// diagnosticEscape decodes mixed quoting and percent escapes in one pass.
func diagnosticEscape(text string, form bool) (string, int, bool) {
	switch {
	case form && strings.HasPrefix(text, "+"):
		return " ", 1, true
	case len(text) >= 3 && text[0] == '%':
		return diagnosticHexByte(text[1:3], 3)
	default:
		return diagnosticQuoteEscape(text)
	}
}

func diagnosticQuoteEscape(text string) (string, int, bool) {
	if len(text) < 2 || text[0] != '\\' {
		return "", 0, false
	}
	if text[1] == '/' {
		return "/", 2, true
	}
	if token, ok := diagnosticSurrogatePair(text); ok {
		return token, 12, true
	}
	if text[1] == 'x' {
		if len(text) < 4 {
			return "", 0, false
		}
		return diagnosticHexByte(text[2:4], 4)
	}
	r, _, tail, err := strconv.UnquoteChar(text, '"')
	if err != nil {
		return "", 0, false
	}
	return string(r), len(text) - len(tail), true
}

func diagnosticHexByte(hex string, size int) (string, int, bool) {
	value, err := strconv.ParseUint(hex, 16, 8)
	if err != nil {
		return "", 0, false
	}
	return string([]byte{byte(value)}), size, true
}

func diagnosticSurrogatePair(text string) (string, bool) {
	if !hasDiagnosticSurrogateShape(text) {
		return "", false
	}
	first, ok := diagnosticCodeUnit(text[2:6], 0xd800, 0xdbff)
	if !ok {
		return "", false
	}
	second, ok := diagnosticCodeUnit(text[8:12], 0xdc00, 0xdfff)
	if !ok {
		return "", false
	}
	return string(utf16.DecodeRune(first, second)), true
}

func hasDiagnosticSurrogateShape(text string) bool {
	return len(text) >= 12 && text[1] == 'u' && text[6] == '\\' && text[7] == 'u'
}

func diagnosticCodeUnit(text string, low, high uint64) (rune, bool) {
	value, err := strconv.ParseUint(text, 16, 16)
	if err != nil || value < low || value > high {
		return 0, false
	}
	return rune(uint16(value)), true
}

func appendDiagnosticBytes(b *strings.Builder, starts, ends *[]int, token string, start, end int) {
	b.WriteString(token)
	for range len(token) {
		*starts = append(*starts, start)
		*ends = append(*ends, end)
	}
}

func composeDiagnosticMapping(outer normalizedDiagnostic, inner *normalizedDiagnostic) {
	for i := range len(inner.text) {
		start, end := inner.starts[i], inner.ends[i]
		inner.starts[i] = outer.starts[start]
		inner.ends[i] = outer.ends[end-1]
	}
}

func (n normalizedDiagnostic) originalRange(start, end int) diagnosticRange {
	return diagnosticRange{start: n.starts[start], end: n.ends[end-1]}
}

// RedactDiagnosticBearer hides bearer credentials without consulting the secret registry.
func RedactDiagnosticBearer(text string) string {
	return diagnosticBearerValue.ReplaceAllString(text, "Bearer [REDACTED]")
}

// EscapeDiagnosticControl makes terminal controls visible while retaining diagnostic layout.
func EscapeDiagnosticControl(text string) string {
	if strings.IndexFunc(text, isEscapedDiagnosticControl) < 0 {
		return text
	}
	var b strings.Builder
	for _, r := range text {
		if isEscapedDiagnosticControl(r) {
			q := strconv.QuoteRune(r)
			b.WriteString(q[1 : len(q)-1])
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isEscapedDiagnosticControl(r rune) bool {
	return (unicode.IsControl(r) && r != '\n' && r != '\t') || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Cf)
}

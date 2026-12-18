package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

type apiCall string

type json200Response[T any] interface {
	k0rdent.HTTPResulter
	GetJSON200() *T
}

func readJSON200[T any](got json200Response[T], err error) (*T, *http.Response, []byte, error) {
	if err != nil {
		return nil, nil, nil, err
	}
	resp, raw := got.HTTPResult()
	return got.GetJSON200(), resp, raw, nil
}

func rawWriteResult(response k0rdent.HTTPResulter, err error) (*http.Response, []byte, error) {
	if err != nil {
		return nil, nil, err
	}
	httpResponse, body := response.HTTPResult()
	return httpResponse, body, nil
}

func addAPIErrorHiding(diags *diag.Diagnostics, secret string, what apiCall, resp *http.Response, body []byte, transportErr error) {
	var got diag.Diagnostics
	addAPIErrorWithDetail(&got, what, resp, body, transportErr, apiErrorDetailRaw)
	addDiagnosticsHiding(diags, secret, got)
}

func addDiagnosticsHiding(diags *diag.Diagnostics, secret string, got diag.Diagnostics) {
	for _, d := range got {
		addDiagnosticHiding(diags, secret, d.Summary(), d.Detail(), d.Severity())
	}
}

func addDiagnosticHiding(diags *diag.Diagnostics, secret, summary, detail string, severity diag.Severity) {
	if secret != "" {
		summary = strings.ReplaceAll(summary, secret, "[REDACTED]")
		detail = strings.ReplaceAll(detail, secret, "[REDACTED]")
	}
	summary = escapeControl(redactDiagnosticCredentials(summary))
	detail = escapeControl(redactDiagnosticCredentials(detail))
	if severity == diag.SeverityError {
		diags.AddError(summary, detail)
	} else {
		diags.AddWarning(summary, detail)
	}
}

func addAPIError(diags *diag.Diagnostics, what apiCall, resp *http.Response, body []byte, transportErr error) {
	addAPIErrorHiding(diags, "", what, resp, body, transportErr)
}

func addAPIErrorWithDetail(diags *diag.Diagnostics, what apiCall, resp *http.Response, body []byte, transportErr error,
	detail func(*k0rdent.APIError) string,
) {
	if transportErr != nil {
		summary := fmt.Sprintf("Could not %s", what)
		if addMintError(diags, summary, transportErr) {
			return
		}
		if errors.Is(transportErr, behavior.ErrResponseBodyLimit) {
			diags.AddError(summary, responseBodyLimitDetail(transportErr))
			return
		}
		diags.AddError(
			summary,
			"The request did not complete: "+transportErrorDetail(transportErr)+requestIDLine(requestIDIn(transportErr)),
		)
		return
	}

	err := k0rdent.CheckResponse(resp, body)
	if err == nil {
		// A successful body can carry a one-time secret. See ADR 7.
		status, contentType, id := "no response", "", ""
		if resp != nil {
			status, contentType, id = resp.Status, resp.Header.Get("Content-Type"), k0rdent.RequestIDFromHeader(resp.Header)
		}
		if contentType == "" {
			contentType = "none given"
		}
		diags.AddError(
			fmt.Sprintf("Unexpected response when asked to %s", what),
			fmt.Sprintf("The platform answered %s, content type %s, which this client "+
				"does not know how to read. The body isn't shown, because a successful answer can carry a "+
				"value the platform shows only once.", status, contentType)+requestIDLine(id),
		)
		return
	}

	var apiErr *k0rdent.APIError
	if !errors.As(err, &apiErr) {
		diags.AddError(fmt.Sprintf("Could not %s", what), err.Error())
		return
	}
	diags.AddError(fmt.Sprintf("Could not %s", what), detail(apiErr))
}

func addTypedAPIError(diags *diag.Diagnostics, what apiCall, err error) {
	var got diag.Diagnostics
	addTypedAPIErrorRaw(&got, what, err)
	addDiagnosticsHiding(diags, "", got)
}

func addTypedAPIErrorRaw(diags *diag.Diagnostics, what apiCall, err error) {
	if errors.Is(err, behavior.ErrResponseBodyLimit) {
		addAPIErrorWithDetail(diags, what, nil, nil, err, apiErrorDetailRaw)
		return
	}
	var apiErr *k0rdent.APIError
	switch {
	case errors.Is(err, k0rdent.ErrTokenMint) || !errors.As(err, &apiErr) || apiErr.StatusCode == 0:
		addAPIErrorWithDetail(diags, what, nil, nil, err, apiErrorDetailRaw)
	case apiErr.StatusCode/100 == 2 && apiErr.Message == "":
		addAPIErrorWithDetail(diags, what, &http.Response{
			StatusCode: apiErr.StatusCode, Status: apiErr.Status, Header: apiErr.Header,
		}, nil, nil, apiErrorDetailRaw)
	default:
		diags.AddError(fmt.Sprintf("Could not %s", what), apiErrorDetailRaw(apiErr))
	}
}

func addWaitError(diags *diag.Diagnostics, summary string, err error) {
	var got diag.Diagnostics
	addWaitErrorRaw(&got, summary, err)
	addDiagnosticsHiding(diags, "", got)
}

func addWaitErrorRaw(diags *diag.Diagnostics, summary string, err error) {
	if errors.Is(err, behavior.ErrResponseBodyLimit) {
		diags.AddError(summary, responseBodyLimitDetail(err))
		return
	}
	if addMintError(diags, summary, err) {
		return
	}
	var apiErr *k0rdent.APIError
	if errors.As(err, &apiErr) {
		diags.AddError(summary, apiErrorDetailRaw(apiErr))
		return
	}
	diags.AddError(summary, waitErrorDetail(err))
}

func responseBodyLimitDetail(err error) string {
	detail := transportErrorDetail(err)
	lines := strings.Split(detail, "\n")
	for i, line := range lines {
		if strings.Contains(line, behavior.ErrResponseBodyLimit.Error()) {
			detail = line
			var apiErr *k0rdent.APIError
			if i > 0 && errors.As(err, &apiErr) && apiErr.StatusCode >= http.StatusMultipleChoices {
				context := strings.SplitN(lines[0], " (", 2)[0]
				detail = context + "\n" + line
			}
			break
		}
	}
	return "The response body exceeded the size limit: " + detail + requestIDLine(requestIDIn(err))
}

func transportErrorDetail(err error) string {
	return withoutInlineRequestID(err)
}

func addAdvisedError(diags *diag.Diagnostics, summary, advice string, err error) {
	var got diag.Diagnostics
	addAdvisedErrorRaw(&got, summary, advice, err)
	addDiagnosticsHiding(diags, "", got)
}

func addAdvisedErrorRaw(diags *diag.Diagnostics, summary, advice string, err error) {
	if addMintError(diags, summary, err) {
		return
	}
	detail := waitErrorDetail(err)
	var apiErr *k0rdent.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode != 0 {
		detail = apiErrorDetailGuidedRaw(apiErr, advice == "")
	}
	if advice != "" {
		detail += "\n\n" + advice
	}
	diags.AddError(summary, detail)
}

func addMintError(diags *diag.Diagnostics, summary string, err error) bool {
	if !errors.Is(err, k0rdent.ErrTokenMint) {
		return false
	}
	noToken := summary + " because the provider couldn't get an access token"
	refused := summary + " because the platform refused the provider's credential"
	var apiErr *k0rdent.APIError
	if !errors.As(err, &apiErr) {
		diags.AddError(noToken, withoutInlineRequestID(err)+requestIDLine(requestIDIn(err)))
		return true
	}
	switch apiErr.StatusCode {
	case http.StatusUnauthorized:
		diags.AddError(refused,
			apiErrorDetailRaw(apiErr)+"\n\n"+fmt.Sprintf(
				"The token endpoint doesn't accept the credential in %s and %s, or %s. Check that it's "+
					"the one issued for this endpoint, and that its service account is still enabled and "+
					"the credential hasn't been deleted. Running again won't help until it's fixed.",
				EnvVar(envClientID), EnvVar(envClientSecret), EnvVar(envAPIKey)))
	case http.StatusForbidden:
		diags.AddError(refused,
			apiErrorDetailRaw(apiErr)+"\n\n"+
				"The token endpoint accepted the credential and won't issue it a token. "+
				"The platform's answer above says why.")
	case http.StatusTooManyRequests:
		diags.AddError(noToken,
			apiErrorDetailNextRaw(apiErr, mintThrottledAdvice(err, apiErr)))
	default:
		diags.AddError(noToken, apiErrorDetailRaw(apiErr))
	}
	return true
}

const mintsPerMinute = 10

func mintThrottledAdvice(err error, apiErr *k0rdent.APIError) string {
	var waits string
	next := "Run again in a minute."
	var refused *refusedWaitError
	if errors.As(err, &refused) {
		w := refused.waits()
		waits = strings.ToUpper(w[:1]) + w[1:] + ".\n\n"
		next = "Wait as long as the platform asked, then run again."
	}
	if apiErr.Header.Get("Retry-After") == "" {
		return waits + "This 429 came without a Retry-After, so it's the gateway's limit on requests from " +
			"one client address. Every run from that address shares it. Run fewer at once from one " +
			"address, or apply again in a minute."
	}
	return waits + fmt.Sprintf("The token service limits both requests for one credential and, where enabled, "+
		"failed credential checks from one client address. The response gives the wait for either limit.\n\n"+
		"Check for invalid or expired credentials in runs from this address. A credential gets %[1]d access tokens a minute by default, "+
		"and refused requests count too. Each provider block that calls the platform, aliases included, asks for its own token. "+
		"If concurrent runs share the same credential, start them further apart or give pipelines that run at the same time credentials of their own.\n\n"+
		"%[2]s", mintsPerMinute, next)
}

func apiErrorDetail(apiErr *k0rdent.APIError) string {
	return apiErrorDetailRaw(apiErr)
}

func apiErrorDetailRaw(apiErr *k0rdent.APIError) string {
	return apiErrorDetailGuidedRaw(apiErr, true)
}

func apiErrorDetailGuided(apiErr *k0rdent.APIError, guided bool) string {
	return apiErrorDetailGuidedRaw(apiErr, guided)
}

func apiErrorDetailGuidedRaw(apiErr *k0rdent.APIError, guided bool) string {
	var next string
	if guided {
		next = guidanceFor(apiErr)
	}
	return apiErrorDetailNextRaw(apiErr, next)
}

func apiErrorDetailNext(apiErr *k0rdent.APIError, next string) string {
	return apiErrorDetailNextRaw(apiErr, next)
}

func apiErrorDetailNextRaw(apiErr *k0rdent.APIError, next string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The platform answered %s.", apiErr.Status)
	if apiErr.Message != "" {
		fmt.Fprintf(&b, "\n\n%s", apiErr.Message)
	}
	if apiErr.Reason != "" {
		fmt.Fprintf(&b, "\n\nReason: %s", apiErr.Reason)
	}
	if reasons := apiErr.DetailReasons(); len(reasons) > 0 {
		fmt.Fprintf(&b, "\nDetail reasons: %s", strings.Join(reasons, ", "))
	}
	writeQuotaRefusals(&b, apiErr)
	if advice := regionMismatchAdvice(apiErr); advice != "" {
		fmt.Fprintf(&b, "\n\n%s", advice)
	}
	if next != "" {
		fmt.Fprintf(&b, "\n\n%s", next)
	}
	if apiErr.RequestID != "" {
		fmt.Fprintf(&b, "\n\nRequest id: %s", apiErr.RequestID)
	}
	switch {
	case apiErr.Envelope == k0rdent.EnvelopeGateway:
		b.WriteString("\n\nThe API gateway answered this, so the request didn't reach the service. " +
			"The gateway's answers describe an authentication, authorization or routing decision.")
	case apiErr.StatusCode == http.StatusNotFound && !apiErr.IsServiceNotFound():
		b.WriteString("\n\nThis 404 came without the service's error envelope, so a router or region " +
			"guard in front of the service answered it and the request didn't reach the service.")
	}

	return b.String()
}

type quotaRefusal struct {
	Dimension    string `json:"dimension"`
	Requested    int64  `json:"requested"`
	Admissible   int64  `json:"admissible"`
	BindingScope string `json:"bindingScope"`
	Scopes       []struct {
		Scope    string `json:"scope"`
		TargetID string `json:"targetId"`
		Limit    int64  `json:"limit"`
		Used     int64  `json:"used"`
		Headroom int64  `json:"headroom"`
	} `json:"scopes"`
}

func quotaRefusals(apiErr *k0rdent.APIError) []quotaRefusal {
	var out []quotaRefusal
	for _, d := range apiErr.Details {
		if d[nameReason] != "QUOTA_EXCEEDED" || d["metadata"] == nil {
			continue
		}
		raw, err := json.Marshal(d["metadata"])
		if err != nil {
			continue
		}
		var q quotaRefusal
		if json.Unmarshal(raw, &q) != nil || q.Dimension == "" {
			continue
		}
		out = append(out, q)
	}
	return out
}

func writeQuotaRefusals(b *strings.Builder, apiErr *k0rdent.APIError) {
	for _, q := range quotaRefusals(apiErr) {
		fmt.Fprintf(b, "\n\nQuota %s: requested %d, admissible %d", q.Dimension, q.Requested, q.Admissible)
		if q.BindingScope != "" {
			fmt.Fprintf(b, ", binding scope %s", q.BindingScope)
		}
		b.WriteString(".")
		for _, s := range q.Scopes {
			fmt.Fprintf(b, "\n  %s %s: limit %d, used %d, headroom %d", s.Scope, s.TargetID, s.Limit, s.Used, s.Headroom)
		}
	}
}

// Only the owning service can prove absence. See ADR 2.
func isNotFound(resp *http.Response, body []byte) bool {
	return apiErrorOf(resp, body).IsServiceNotFound()
}

func apiErrorOf(resp *http.Response, body []byte) *k0rdent.APIError {
	var apiErr *k0rdent.APIError
	if errors.As(k0rdent.CheckResponse(resp, body), &apiErr) {
		return apiErr
	}
	return nil
}

type answerError struct {
	status, requestID, says string
}

func (e *answerError) Error() string { return "the platform answered " + e.status + e.says }

func newAnswerError(resp *http.Response, says string) error {
	if resp == nil {
		return &answerError{status: "no response", says: says}
	}
	return &answerError{status: resp.Status, requestID: k0rdent.RequestIDFromHeader(resp.Header), says: says}
}

func answeredWithout(resp *http.Response, what string) error {
	return newAnswerError(resp, " with no "+what)
}

type capacityWaitError struct {
	error
	advice, requestID string
}

func (e capacityWaitError) Unwrap() error { return e.error }

func withCapacityRecovery(err error, resource, reason string, resp *http.Response) error {
	if reason != string(k0rdent.StateReasonINSUFFICIENTCAPACITY) {
		return err
	}
	advice := "Choose a smaller size if the configuration supports it, or apply again later. You can also use a project in another region."
	switch resource {
	case subnetResourceSuffix:
		advice = "Ask for a smaller address block with a larger `prefix_length`, or choose another `address_pool` with space."
	case networkResourceSuffix:
		advice = "Wait for capacity and apply again later, or use a project in another region."
	}
	var id string
	if resp != nil {
		id = k0rdent.RequestIDFromHeader(resp.Header)
	}
	return capacityWaitError{error: err, advice: advice, requestID: id}
}

func waitErrorDetail(err error) string {
	var capacity capacityWaitError
	if errors.As(err, &capacity) {
		return err.Error() + "\n\n" + capacity.advice + requestIDLine(oneLine(capacity.requestID))
	}
	return err.Error() + requestIDLine(requestIDIn(err))
}

func requestIDIn(err error) string {
	var apiErr *k0rdent.APIError
	if errors.As(err, &apiErr) {
		return apiErr.RequestID
	}
	var answer *answerError
	if errors.As(err, &answer) {
		return answer.requestID
	}
	return ""
}

func withoutInlineRequestID(err error) string {
	var apiErr *k0rdent.APIError
	if !errors.As(err, &apiErr) {
		return err.Error()
	}
	return strings.Replace(err.Error(), apiErr.Error(), apiErr.ErrorWithoutRequestID(), 1)
}

func requestIDLine(id string) string {
	if id == "" {
		return ""
	}
	return "\n\nRequest id: " + id
}

func oneLine(text string) string {
	escaped := func(r rune) bool { return unicode.IsControl(r) || isEscapedControl(r) }
	if strings.IndexFunc(text, escaped) < 0 {
		return text
	}
	var b strings.Builder
	for _, r := range text {
		if escaped(r) {
			q := strconv.QuoteRune(r)
			b.WriteString(q[1 : len(q)-1])
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func responseError(resp *http.Response, body []byte) error {
	if err := k0rdent.CheckResponse(resp, body); err != nil {
		return err
	}
	return newAnswerError(resp, ", which this provider does not know how to read")
}

type refusedWaitError struct {
	what, method, path string
	wait               time.Duration
	limit              string
	answer             error
}

func (e *refusedWaitError) Error() string {
	return fmt.Sprintf("%s on %s %s: %s: %v", e.what, e.method, e.path, e.waits(), e.answer)
}

func (e *refusedWaitError) Unwrap() error { return e.answer }

func (e *refusedWaitError) waits() string {
	return fmt.Sprintf("the platform asked for a wait of %s, longer than %s", e.wait, e.limit)
}

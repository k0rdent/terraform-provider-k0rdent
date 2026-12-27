package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// Names one operation for error messages, e.g. "create the cluster". Every
// resource method funnels its failures through addAPIError, so a user sees the same
// three things each time: what the provider tried, what the platform answered, and
// the request id to quote in a support ticket.
type apiCall string

// addAPIError that also hides a secret the call sent, such as a webhook's signing
// secret, which redactDiagnosticText doesn't know.
func addAPIErrorHiding(diags *diag.Diagnostics, secret string, what apiCall, resp *http.Response, body []byte, transportErr error) {
	var got diag.Diagnostics
	addAPIError(&got, what, resp, body, transportErr)
	for _, d := range got {
		summary, detail := d.Summary(), d.Detail()
		if secret != "" {
			summary = redactDiagnosticText(strings.ReplaceAll(summary, secret, "[REDACTED]"))
			detail = redactDiagnosticText(strings.ReplaceAll(detail, secret, "[REDACTED]"))
		}
		if d.Severity() == diag.SeverityError {
			diags.AddError(summary, detail)
		} else {
			diags.AddWarning(summary, detail)
		}
	}
}

// addAPIError turns a transport error or a non-2xx response into a diagnostic.
//
// It does not interpret the status (ADR D4 keeps that out of the client): a 409 on
// a cluster means "a workflow is running", a 409 on a security group something
// else. That is a resource-level decision, taken where the lifecycle is known.
func addAPIError(diags *diag.Diagnostics, what apiCall, resp *http.Response, body []byte, transportErr error) {
	if transportErr != nil {
		if addMintError(diags, fmt.Sprintf("Could not %s", what), transportErr) {
			return
		}
		// A refused wait reaches here as a transport error with the
		// platform's answer inside it.
		diags.AddError(
			fmt.Sprintf("Could not %s", what),
			redactDiagnosticText("The request did not complete: "+withoutInlineRequestID(transportErr)+
				requestIDLine(requestIDIn(transportErr))),
		)
		return
	}

	err := k0rdent.CheckResponse(resp, body)
	if err == nil {
		// The caller believed this response was a failure and the status says
		// otherwise. The body is never quoted: a successful answer is where the
		// platform puts what it shows once, a webhook's signing secret for one,
		// and a diagnostic reaches the console, TF_LOG and a CI log.
		status, contentType, id := "no response", "", ""
		if resp != nil {
			status, contentType, id = resp.Status, resp.Header.Get("Content-Type"), k0rdent.RequestIDFromHeader(resp.Header)
		}
		if contentType == "" {
			contentType = "none given"
		}
		diags.AddError(
			fmt.Sprintf("Unexpected response when asked to %s", what),
			redactDiagnosticText(fmt.Sprintf("The platform answered %s, content type %s, which this provider "+
				"does not know how to read. The body isn't shown, because a successful answer can carry a "+
				"value the platform shows only once.", status, contentType)+requestIDLine(id)),
		)
		return
	}

	var apiErr *k0rdent.APIError
	if !errors.As(err, &apiErr) {
		diags.AddError(fmt.Sprintf("Could not %s", what), redactDiagnosticText(err.Error()))
		return
	}
	diags.AddError(fmt.Sprintf("Could not %s", what), apiErrorDetail(apiErr))
}

// Unwrapped so the diagnostic carries the code and request id like any other, and
// so the raw string is redacted rather than reaching the console.
func addWaitError(diags *diag.Diagnostics, summary string, err error) {
	if addMintError(diags, summary, err) {
		return
	}
	var apiErr *k0rdent.APIError
	if errors.As(err, &apiErr) {
		diags.AddError(summary, apiErrorDetail(apiErr))
		return
	}
	diags.AddError(summary, redactDiagnosticText(err.Error()+requestIDLine(requestIDIn(err))))
}

// With a closing paragraph of advice for refusals where the platform's message
// names the cause but not the way out. It may refer to that message as "above".
// Empty advice adds nothing.
func addAdvisedError(diags *diag.Diagnostics, summary, advice string, err error) {
	if addMintError(diags, summary, err) {
		return
	}
	detail := redactDiagnosticText(err.Error() + requestIDLine(requestIDIn(err)))
	var apiErr *k0rdent.APIError
	if errors.As(err, &apiErr) {
		detail = apiErrorDetailGuided(apiErr, advice == "")
	}
	if advice != "" {
		detail += "\n\n" + redactDiagnosticText(advice)
	}
	diags.AddError(summary, detail)
}

// Reports a request that was never sent because the provider couldn't get an
// access token, and reports whether err was one. A bad credential fails every
// operation the same way, so the summary names the credential and the operation's
// own advice is left out. Only a 401 or 403 from the token endpoint is a refusal of
// the credential; any other mint failure says so without blaming it.
func addMintError(diags *diag.Diagnostics, summary string, err error) bool {
	if !errors.Is(err, k0rdent.ErrTokenMint) {
		return false
	}
	var apiErr *k0rdent.APIError
	if !errors.As(err, &apiErr) {
		diags.AddError(summary+" because the provider couldn't get an access token",
			redactDiagnosticText(withoutInlineRequestID(err)+requestIDLine(requestIDIn(err))))
		return true
	}
	switch apiErr.StatusCode {
	case http.StatusUnauthorized:
		diags.AddError(summary+" because the platform refused the provider's credential",
			apiErrorDetail(apiErr)+"\n\n"+redactDiagnosticText(fmt.Sprintf(
				"The token endpoint doesn't accept the credential in %s and %s, or %s. Check that it's "+
					"the one issued for this endpoint, and that its service account is still enabled and "+
					"the credential hasn't been deleted. Running again won't help until it's fixed.",
				EnvVar(envClientID), EnvVar(envClientSecret), EnvVar(envAPIKey))))
	case http.StatusForbidden:
		diags.AddError(summary+" because the platform refused the provider's credential",
			apiErrorDetail(apiErr)+"\n\n"+redactDiagnosticText(
				"The token endpoint accepted the credential and won't issue it a token. "+
					"The platform's answer above says why."))
	case http.StatusTooManyRequests:
		diags.AddError(summary+" because the provider couldn't get an access token",
			apiErrorDetailNext(apiErr, mintThrottledAdvice(err, apiErr)))
	default:
		diags.AddError(summary+" because the provider couldn't get an access token", apiErrorDetail(apiErr))
	}
	return true
}

// How many token requests the platform allows one credential in a minute by
// default, refused ones included.
const mintsPerMinute = 10

// The next step for a 429 on the token request, after the transport's retries. The
// platform's per-credential limit sends Retry-After; the gateway's limit on one
// client address never does.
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
	return waits + fmt.Sprintf("The platform gives a credential %[1]d access tokens a minute by default, and "+
		"refused requests count too. Each provider block that calls the platform, aliases included, asks for "+
		"its own token, so runs "+
		"that share this credential and start in the same minute share those %[1]d.\n\n"+
		"%[2]s To stop it happening again, start those runs further apart, or give pipelines that run at "+
		"the same time credentials of their own.", mintsPerMinute, next)
}

func apiErrorDetail(apiErr *k0rdent.APIError) string {
	return apiErrorDetailGuided(apiErr, true)
}

// With guidanceFor as the next step when guided is set. A caller with advice of its
// own leaves it out, so a diagnostic never gives two next steps.
func apiErrorDetailGuided(apiErr *k0rdent.APIError, guided bool) string {
	var next string
	if guided {
		next = guidanceFor(apiErr)
	}
	return apiErrorDetailNext(apiErr, next)
}

func apiErrorDetailNext(apiErr *k0rdent.APIError, next string) string {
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
	case apiErr.StatusCode == http.StatusNotFound && !serviceSaysMissing(apiErr):
		b.WriteString("\n\nThis 404 came without the service's error envelope, so a router or region " +
			"guard in front of the service answered it and the request didn't reach the service.")
	}

	return redactDiagnosticText(b.String())
}

// One details[] entry of a QUOTA_EXCEEDED answer.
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

// Decodes the metadata of every QUOTA_EXCEEDED detail; an entry that doesn't
// decode is skipped.
func quotaRefusals(apiErr *k0rdent.APIError) []quotaRefusal {
	var out []quotaRefusal
	for _, d := range apiErr.Details {
		if d["reason"] != "QUOTA_EXCEEDED" || d["metadata"] == nil {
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

// isNotFound reports whether a response says the resource does not exist.
//
// The client deliberately does not collapse 404s into a nil result (ADR D4), so
// every caller that cares has to ask. Only the service that owns a resource can say
// it is missing, and it says so with the contract's error envelope: a 404 without
// one stopped short of the service, and taking it as "gone" would drop a live
// resource from state or end a destroy without sending the DELETE.
func isNotFound(resp *http.Response, body []byte) bool {
	return serviceSaysMissing(apiErrorOf(resp, body))
}

// The one rule for a 404 meaning the resource is gone: it came from the service, in
// the contract's error envelope. isNotFound applies it to a response and
// apiErrorDetail to a decoded error, so the two can't disagree.
func serviceSaysMissing(apiErr *k0rdent.APIError) bool {
	return apiErr != nil && apiErr.StatusCode == http.StatusNotFound && apiErr.FromService()
}

// Decodes a failed response, or returns nil when it is not one.
func apiErrorOf(resp *http.Response, body []byte) *k0rdent.APIError {
	var apiErr *k0rdent.APIError
	if errors.As(k0rdent.CheckResponse(resp, body), &apiErr) {
		return apiErr
	}
	return nil
}

var bearerValue = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/-]+`)

// The final boundary before an API failure reaches Terraform output, TF_LOG
// included, so the platform's control characters are escaped here too.
//
// Both the raw and the trimmed form are replaced: resolveSettings trims every
// variable, so a secret exported with a trailing newline travels trimmed.
func redactDiagnosticText(text string) string {
	for _, name := range []string{EnvVar(envClientID), EnvVar(envClientSecret), EnvVar(envAPIKey)} {
		value := os.Getenv(name)
		if value == "" {
			continue
		}
		text = strings.ReplaceAll(text, value, "[REDACTED]")
		if trimmed := strings.TrimSpace(value); trimmed != "" && trimmed != value {
			text = strings.ReplaceAll(text, trimmed, "[REDACTED]")
		}
	}
	return escapeControl(bearerValue.ReplaceAllString(text, "Bearer [REDACTED]"))
}

// Shows each control character the way %q would, `\x1b` for an ESC, so a terminal
// prints it instead of acting on it: an escape sequence could recolour the console,
// rewrite the window title or erase the lines above. Newline and tab lay a
// diagnostic out, and stay.
//
// It runs after redaction so a secret is matched as it was sent. Text with no
// control character keeps its invalid UTF-8 bytes, which terraform-plugin-go
// replaces before sending a diagnostic either way.
func escapeControl(text string) string {
	if strings.IndexFunc(text, isEscapedControl) < 0 {
		return text
	}
	var b strings.Builder
	for _, r := range text {
		if isEscapedControl(r) {
			q := strconv.QuoteRune(r)
			b.WriteString(q[1 : len(q)-1])
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// A control character other than newline and tab, or a line separator, paragraph
// separator or format character such as a bidi override: those aren't control
// characters and still reorder what's shown.
func isEscapedControl(r rune) bool {
	return (unicode.IsControl(r) && r != '\n' && r != '\t') || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Cf)
}

// A response that isn't a failure and carries nothing the caller can use. Not an
// *k0rdent.APIError, since a caller branching on one mustn't see it, but it keeps
// the request id so the diagnostic can name the answer.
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

// The error for a success with no body, e.g. "the platform answered 200 OK with no
// cluster".
func answeredWithout(resp *http.Response, what string) error {
	return newAnswerError(resp, " with no "+what)
}

// Finds the request id of whatever answer err carries, so a diagnostic built from
// an error rather than a response can still name it.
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

// err's text with the request id left out of the platform's answer inside it, since
// the diagnostic gives the id its own line and one copy is what a support ticket
// needs.
func withoutInlineRequestID(err error) string {
	var apiErr *k0rdent.APIError
	if !errors.As(err, &apiErr) {
		return err.Error()
	}
	return strings.Replace(err.Error(), apiErr.Error(), apiErr.ErrorWithoutRequestID(), 1)
}

// The closing line apiErrorDetail writes, for details built some other way.
func requestIDLine(id string) string {
	if id == "" {
		return ""
	}
	return "\n\nRequest id: " + id
}

package provider

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

type apiCall string

type staleClusterBinding struct{ expected, live string }

func (e staleClusterBinding) Error() string {
	return fmt.Sprintf("The plan was based on %q, and the platform reports %q. Plan again before changing the cluster.", e.expected, e.live)
}

func addStaleClusterBinding(diags *diag.Diagnostics, err error) bool {
	stale, ok := errors.AsType[staleClusterBinding](err)
	if !ok {
		return false
	}
	addDiagnosticHiding(diags, "", "Cluster binding changed since the plan", stale.Error(), diag.SeverityError, path.Root(nameClusterType))
	return true
}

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

func apiErrorDiagnostics(what apiCall, resp *http.Response, body []byte, transportErr error) diag.Diagnostics {
	var got diag.Diagnostics
	addAPIErrorRaw(&got, what, resp, body, transportErr)
	return got
}

func addDiagnosticsHiding(diags *diag.Diagnostics, secret string, got diag.Diagnostics) {
	for _, d := range got {
		if attributed, ok := d.(diag.DiagnosticWithPath); ok {
			addDiagnosticHiding(diags, secret, d.Summary(), d.Detail(), d.Severity(), attributed.Path())
		} else {
			addDiagnosticHiding(diags, secret, d.Summary(), d.Detail(), d.Severity())
		}
	}
}

func addDiagnosticHiding(diags *diag.Diagnostics, secret, summary, detail string, severity diag.Severity, at ...path.Path) {
	if secret != "" {
		summary = strings.ReplaceAll(summary, secret, "[REDACTED]")
		detail = strings.ReplaceAll(detail, secret, "[REDACTED]")
	}
	summary = escapeControl(redactDiagnosticCredentials(summary))
	detail = escapeControl(redactDiagnosticCredentials(detail))
	switch {
	case severity == diag.SeverityError && len(at) != 0:
		diags.AddAttributeError(at[0], summary, detail)
	case severity == diag.SeverityError:
		diags.AddError(summary, detail)
	case len(at) != 0:
		diags.AddAttributeWarning(at[0], summary, detail)
	default:
		diags.AddWarning(summary, detail)
	}
}

func addAPIError(diags *diag.Diagnostics, what apiCall, resp *http.Response, body []byte, transportErr error) {
	addDiagnosticsHiding(diags, "", apiErrorDiagnostics(what, resp, body, transportErr))
}

func addAPIErrorRaw(diags *diag.Diagnostics, what apiCall, resp *http.Response, body []byte, transportErr error) {
	if transportErr != nil {
		if addStaleClusterBinding(diags, transportErr) {
			return
		}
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
			"The request did not complete: "+withoutInlineRequestID(transportErr)+errorRequestIDs(transportErr),
		)
		return
	}

	apiErr := k0rdent.NewAPIError(resp, body)
	if resp == nil || apiErr.StatusCode/100 == 2 {
		addUnexpectedAPIResponse(diags, what, apiErr)
		return
	}
	addAPIRefusal(diags, fmt.Sprintf("Could not %s", what), apiErrorDetail(apiErr), apiErr)
}

func addUnexpectedAPIResponse(diags *diag.Diagnostics, what apiCall, apiErr *k0rdent.APIError) {
	// A successful body can carry a one-time secret. See ADR 7.
	status, contentType := apiErr.Status, apiErr.Header.Get("Content-Type")
	if status == "" {
		status = "no response"
	}
	if contentType == "" {
		contentType = "none given"
	}
	diags.AddError(
		fmt.Sprintf("Unexpected response when asked to %s", what),
		fmt.Sprintf("The platform answered %s, content type %s, which this client "+
			"does not know how to read. The body isn't shown, because a successful answer can carry a "+
			"value the platform shows only once.", status, contentType)+diagnosticRequestIDs(apiErr.Attempt, apiErr.RequestID),
	)
}

func addAPIRefusal(diags *diag.Diagnostics, summary, detail string, apiErr *k0rdent.APIError) {
	fields := rejectedAPIFields(apiErr)
	if len(fields) == 0 {
		diags.AddError(summary, detail)
		return
	}
	for _, field := range fields {
		named := fmt.Sprintf("The platform rejected the request and reported field %q.\n\n%s", field, detail)
		if attribute, ok := submitAttribute(apiErr.Operation, field); ok {
			diags.AddAttributeError(attribute, summary, named)
		} else {
			diags.AddError(summary, named)
		}
	}
}

func addTypedAPIError(diags *diag.Diagnostics, what apiCall, err error) {
	var got diag.Diagnostics
	var apiErr *k0rdent.APIError
	switch {
	case errors.Is(err, behavior.ErrResponseBodyLimit), errors.Is(err, k0rdent.ErrTokenMint),
		!errors.As(err, &apiErr) || apiErr.StatusCode == 0:
		addAPIErrorRaw(&got, what, nil, nil, err)
	case apiErr.StatusCode/100 == 2 && apiErr.Message == "":
		addUnexpectedAPIResponse(&got, what, apiErr)
	default:
		addAPIRefusal(&got, fmt.Sprintf("Could not %s", what), apiErrorDetail(apiErr), apiErr)
	}
	addDiagnosticsHiding(diags, "", got)
}

func responseBodyLimitDetail(err error) string {
	detail := withoutInlineRequestID(err)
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
	return "The response body exceeded the size limit: " + detail + errorRequestIDs(err)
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
	if apiErr, ok := errors.AsType[*k0rdent.APIError](err); ok && apiErr.StatusCode != 0 {
		addAPIRefusal(diags, summary, withErrorAdvice(apiErrorDetailGuided(apiErr, advice == ""), advice), apiErr)
		return
	}
	diags.AddError(summary, withErrorAdvice(waitErrorDetail(err), advice))
}

func withErrorAdvice(detail, advice string) string {
	if advice == "" {
		return detail
	}
	return detail + "\n\n" + advice
}

// Only the owning service can prove absence. See ADR 2.
func isNotFound(resp *http.Response, body []byte) bool {
	return apiErrorOf(resp, body).IsServiceNotFound()
}

func apiErrorOf(resp *http.Response, body []byte) *k0rdent.APIError {
	if apiErr, ok := errors.AsType[*k0rdent.APIError](k0rdent.CheckResponse(resp, body)); ok {
		return apiErr
	}
	return nil
}

func addWaitError(diags *diag.Diagnostics, summary string, err error) {
	if addStaleClusterBinding(diags, err) {
		return
	}
	var got diag.Diagnostics
	if errors.Is(err, behavior.ErrResponseBodyLimit) {
		got.AddError(summary, responseBodyLimitDetail(err))
	} else {
		addAdvisedErrorRaw(&got, summary, "", err)
	}
	addDiagnosticsHiding(diags, "", got)
}

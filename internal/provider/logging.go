package provider

import (
	"maps"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// Never log headers, bodies or query strings: the mint and kubeconfig bodies carry credentials.
type loggingTransport struct{ base http.RoundTripper }

func (t loggingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.base == nil {
		return nil, errNoBase("request log")
	}
	ctx := req.Context()
	started := time.Now()
	fields := requestAttemptFields(map[string]any{
		nameMethod: req.Method,
		"path":     k0rdent.RequestPathWithoutEndpoint(req.URL),
	}, req)
	tflog.Trace(ctx, "platform request", maps.Clone(fields))

	resp, err := t.base.RoundTrip(req)
	observePlatformDeprecation(req, resp)
	fields["duration"] = time.Since(started).Round(time.Millisecond).String()
	if err != nil {
		// Transport errors can wrap an upstream answer, so redaction applies.
		fields[nameError] = redactDiagnosticText(err.Error())
		tflog.Trace(ctx, "platform request failed before a response", fields)
		return nil, err
	}

	fields[nameStatus] = resp.StatusCode
	if id := k0rdent.RequestIDFromHeader(resp.Header); id != "" {
		fields["request_id"] = id
	}
	tflog.Trace(ctx, "platform response", fields)

	return resp, nil
}

func withRequestID(fields map[string]any, resp *http.Response, body []byte) map[string]any {
	// Storage counts the refused raise. Create counts the upcoming retry.
	// Reserve attempt for the HTTP send that produced this response.
	if lifecycle, ok := fields[nameAttempt]; ok {
		fields["lifecycle_attempt"] = lifecycle
		delete(fields, nameAttempt)
	}
	if resp == nil {
		return fields
	}
	requestAttemptFields(fields, resp.Request)
	id := k0rdent.RequestIDFromHeader(resp.Header)
	if apiErr := apiErrorOf(resp, body); apiErr != nil && apiErr.RequestID != "" {
		id = apiErr.RequestID
	}
	if id != "" {
		fields["request_id"] = id
	}
	return fields
}

func requestAttemptFields(fields map[string]any, req *http.Request) map[string]any {
	if attempt := k0rdent.RequestAttemptFrom(req); attempt.ID != "" {
		fields["operation_id"] = attempt.ID
		fields[nameAttempt] = attempt.Number
	}
	return fields
}

package provider

import (
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// loggingTransport writes one TRACE line per request: method, path, status,
// duration and the platform's correlation id. TRACE rather than DEBUG, which is
// where a user looks at their own configuration. Headers, bodies and query strings
// are never logged: the mint and kubeconfig bodies carry credentials.
type loggingTransport struct{ base http.RoundTripper }

func (t loggingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.base == nil {
		return nil, errNoBase("request log")
	}
	ctx := req.Context()
	started := time.Now()
	tflog.Trace(ctx, "platform request", map[string]any{
		nameMethod: req.Method,
		"path":     req.URL.Path,
	})

	resp, err := t.base.RoundTrip(req)
	elapsed := time.Since(started).Round(time.Millisecond)
	if err != nil {
		// Transport errors can wrap an upstream answer, so redaction applies.
		tflog.Trace(ctx, "platform request failed before a response", map[string]any{
			nameMethod: req.Method,
			"path":     req.URL.Path,
			"duration": elapsed.String(),
			nameError:  redactDiagnosticText(err.Error()),
		})
		return nil, err
	}

	fields := map[string]any{
		nameMethod: req.Method,
		"path":     req.URL.Path,
		nameStatus: resp.StatusCode,
		"duration": elapsed.String(),
	}
	// On a failure the id also reaches the operator through the diagnostic; on a
	// success this is the only place it goes.
	if id := k0rdent.RequestIDFromHeader(resp.Header); id != "" {
		fields["request_id"] = id
	}
	tflog.Trace(ctx, "platform response", fields)

	return resp, nil
}

// withRequestID adds the platform's request id to fields. The error body's id wins
// over the header's, since the contract says it mirrors the headers.
func withRequestID(fields map[string]any, resp *http.Response, body []byte) map[string]any {
	if resp == nil {
		return fields
	}
	id := k0rdent.RequestIDFromHeader(resp.Header)
	if apiErr := apiErrorOf(resp, body); apiErr != nil && apiErr.RequestID != "" {
		id = apiErr.RequestID
	}
	if id != "" {
		fields["request_id"] = id
	}
	return fields
}

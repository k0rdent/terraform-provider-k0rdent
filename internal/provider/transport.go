package provider

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/kubeconfig"
)

// Use a separate pool so closing the shared idle connections cannot abort provider requests.
// Loopback endpoints, the only ones allowed over http, never go through a proxy.
func NewPlatformTransport() *http.Transport {
	transport := k0rdent.NewPlatformTransport(http.DefaultTransport)
	transport.OnProxyConnectResponse = func(_ context.Context, _ *url.URL, _ *http.Request, answer *http.Response) error {
		if answer.StatusCode == http.StatusOK {
			return nil
		}
		return &proxyRefusal{status: answer.StatusCode}
	}
	return transport
}

// proxyRefusal is a proxy's answer in place of a connection to the endpoint.
// net/http reports only the status text, which reads as the endpoint's own.
type proxyRefusal struct{ status int }

func (e *proxyRefusal) Error() string {
	return strings.TrimSpace(fmt.Sprintf("the proxy answered %d %s", e.status, http.StatusText(e.status)))
}

func (e *proxyRefusal) advice() string {
	switch {
	case e.status == http.StatusProxyAuthRequired:
		return "The proxy needs a user name and password, or doesn't accept the ones it got. Check them in " +
			"HTTPS_PROXY. If the endpoint doesn't need the proxy, add its host to NO_PROXY."
	case e.status >= http.StatusInternalServerError:
		return "The proxy is running but couldn't reach the endpoint. Check the host name in the configured " +
			"endpoint, and that the proxy can reach it. If the endpoint doesn't need the proxy, add its host to NO_PROXY."
	}
	return "The proxy is running but refused to connect to the endpoint. Check that the proxy's rules allow the " +
		"endpoint's host. If the endpoint doesn't need the proxy, add its host to NO_PROXY."
}

func errNoBase(wrapper string) error {
	return fmt.Errorf("the provider's %s has no transport under it to send the request through. "+
		"This is a bug in the provider", wrapper)
}

type regionMismatchTransport struct {
	next   http.RoundTripper
	lookup func(ctx context.Context, project string) (string, bool)
}

// Replay bytes and any read error after inspecting the refusal.
func (t *regionMismatchTransport) annotate(req *http.Request, resp *http.Response) *http.Response {
	if resp.StatusCode != http.StatusConflict || t.lookup == nil {
		return resp
	}
	id, _ := k0rdent.OperationIDFromContext(req.Context())
	operation, ok := k0rdent.Operations[id]
	if !ok {
		return resp
	}
	p, ok := operation.Route().Params(req.URL.EscapedPath())
	if !ok || p[nameRegion] == "" || p[nameProject] == "" {
		return resp
	}
	const regionMismatchBodyLimit = 1 << 20
	readLimit := int64(regionMismatchBodyLimit)
	isKubeconfigDownload := id == "getClusterKubeconfig"
	if isKubeconfigDownload {
		// Let the credential reader detect and report its own limit.
		readLimit = kubeconfig.MaxDownloadBytes + 1
	}
	body, complete := peekMismatchBody(resp, readLimit)
	if !complete {
		return resp
	}
	if !k0rdent.NewAPIError(resp, body).HasReason(regionMismatch) {
		return resp
	}
	asked, project := p[nameRegion], p[nameProject]
	resp.Header.Set(mismatchProjectHeader, project)
	resp.Header.Set(mismatchAskedHeader, asked)
	if region, ok := t.lookup(req.Context(), project); ok {
		resp.Header.Set(mismatchRegionHeader, region)
	}
	return resp
}

func peekMismatchBody(resp *http.Response, limit int64) ([]byte, bool) {
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, limit))
	switch {
	case readErr != nil:
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), failingReader{readErr}))
	case int64(len(body)) == limit:
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), resp.Body), resp.Body}
	default:
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(body))
		return body, true
	}
	return nil, false
}

func (t *regionMismatchTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	return t.annotate(req, resp), nil
}

// createAnswerTransport sits under the retry layer, so only the one HTTP send
// outlives an interrupt. The token request, retries, backoff and lookups still
// stop at once.
type createAnswerTransport struct {
	base  http.RoundTripper
	grace time.Duration
}

func (t createAnswerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	operation, _ := k0rdent.OperationIDFromContext(ctx)
	if marked, ok := ctx.Value(createAnswerKey{}).(string); !ok || marked != operation || ctx.Err() != nil || req.Body == nil {
		return t.base.RoundTrip(req)
	}
	ctx, send, release := outliveInterrupt(ctx, t.grace)
	req = req.WithContext(ctx)
	req.Body = sendingBody{req.Body, send}
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		release()
		return resp, err
	}
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: release}
	return resp, nil
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

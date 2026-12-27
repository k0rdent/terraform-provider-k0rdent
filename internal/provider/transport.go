package provider

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/kubeconfig"
)

// Use a separate pool so closing the shared idle connections cannot abort provider requests.
// Loopback endpoints, the only ones allowed over http, never go through a proxy.
func NewPlatformTransport() *http.Transport {
	return k0rdent.NewPlatformTransport(http.DefaultTransport)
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
	if marked, ok := ctx.Value(createAnswerKey{}).(string); !ok || marked != operation || ctx.Err() != nil {
		return t.base.RoundTrip(req)
	}
	ctx, release := outliveInterrupt(ctx, t.grace)
	resp, err := t.base.RoundTrip(req.WithContext(ctx))
	if err != nil || resp == nil || resp.Body == nil {
		release()
		return resp, err
	}
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: release}
	return resp, nil
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

package provider

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/kubeconfig"
)

// Use a separate pool so closing the shared idle connections cannot abort provider requests.
func NewPlatformTransport() *http.Transport {
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		return base.Clone()
	}
	return goDefaultTransport()
}

func goDefaultTransport() *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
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
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, readLimit))
	_ = resp.Body.Close()
	if readErr != nil {
		resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), failingReader{readErr}))
		return resp
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	if isKubeconfigDownload && len(body) > kubeconfig.MaxDownloadBytes {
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

func (t *regionMismatchTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	return t.annotate(req, resp), nil
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

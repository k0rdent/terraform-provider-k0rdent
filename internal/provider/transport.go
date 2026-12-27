package provider

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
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

type route []string

func routeOf(id string) route {
	op, ok := k0rdent.Operations[id]
	if !ok {
		panic("the client has no operation " + id)
	}
	return strings.Split(strings.Trim(op.Path, "/"), "/")
}

// Match the escaped path suffix so endpoint prefixes and escaped slashes work.
func (r route) params(ref string) (map[string]string, bool) {
	u, err := url.Parse(ref)
	if err != nil {
		return nil, false
	}
	got := strings.Split(strings.Trim(u.EscapedPath(), "/"), "/")
	if len(got) < len(r) {
		return nil, false
	}
	got = got[len(got)-len(r):]
	out := map[string]string{}
	for i, want := range r {
		name, isParam := strings.CutPrefix(want, "{")
		if !isParam {
			if want != got[i] {
				return nil, false
			}
			continue
		}
		v, err := url.PathUnescape(got[i])
		if err != nil || v == "" {
			return nil, false
		}
		out[strings.TrimSuffix(name, "}")] = v
	}
	return out, true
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
	if _, ok := k0rdent.Operations[id]; !ok {
		return resp
	}
	p, ok := routeOf(id).params(req.URL.EscapedPath())
	if !ok || p[nameRegion] == "" || p[nameProject] == "" {
		return resp
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	if readErr != nil {
		resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), failingReader{readErr}))
		return resp
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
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

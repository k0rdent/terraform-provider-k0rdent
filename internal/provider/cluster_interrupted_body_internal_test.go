package provider

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestClusterInterrupted201BodyThenAbsenceDoesNotResend(t *testing.T) {
	t.Parallel()
	p := &interruptedClusterProvider{
		aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))},
		platform:   hardwarePlatform(t, "cluster"),
	}
	kind := pendingKinds()["cluster"]
	config := kind.plan(t, kind.build(&Meta{}))
	config[onCreateTimeoutAttribute] = str(createTimeoutKeeps)
	run := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, config, map[string]string{"create": "5s"}, p)
	null := tftypes.NewValue(run.obj, nil)
	got := run.apply(t.Context(), null, run.plan(null, nil))

	if !p.interrupted.Load() || !p.sawAbsence.Load() {
		t.Fatalf("expected a 201 body read failure followed by a 404, got interrupted=%t and absent=%t", p.interrupted.Load(), p.sawAbsence.Load())
	}
	checkStoppedCreateWrites(t, p.platform)
	checkUnverifiedClusterAbsent(t, got)
}

type interruptedClusterProvider struct {
	*aiProvider
	platform    *slowPlatform
	interrupted atomic.Bool
	sawAbsence  atomic.Bool
}

func (p *interruptedClusterProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	p.aiProvider.Configure(ctx, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	t := p.platform.t
	meta, ok := resp.ResourceData.(*Meta)
	if !ok || meta == nil {
		t.Fatalf("provider configuration returned %T, want *Meta", resp.ResourceData)
	}
	client, err := k0rdent.NewClientWithResponses("http://127.0.0.1", k0rdent.WithHTTPClient(p))
	if err != nil {
		t.Fatal(err)
	}
	meta.Client = client
	meta.Wait.OwnedVPCWindow = 0
}

func (p *interruptedClusterProvider) Do(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	p.platform.handler().ServeHTTP(rec, req)
	resp := rec.Result()
	switch {
	case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/clusters"):
		if resp.StatusCode != http.StatusCreated {
			p.platform.t.Errorf("cluster create returned %d, want 201", resp.StatusCode)
			break
		}
		p.platform.reap()
		// Deliver the headers and part of the real receipt before the transfer fails.
		resp.Body = interruptedClusterReceipt{resp.Body, &p.interrupted}
	case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/"+p.platform.id) && p.interrupted.Load():
		if resp.StatusCode == http.StatusNotFound {
			p.sawAbsence.Store(true)
		}
	}
	return resp, nil
}

type interruptedClusterReceipt struct {
	io.ReadCloser
	interrupted *atomic.Bool
}

func (r interruptedClusterReceipt) Read(buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	n, err := r.ReadCloser.Read(buf[:1])
	if n == 0 {
		return 0, err
	}
	r.interrupted.Store(true)
	return n, io.ErrUnexpectedEOF
}

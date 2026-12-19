package provider

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	pfw "github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// versionRefusalProvider refuses the version lookup and cuts the VPC list
// after the wait and final reads of the cluster.
type versionRefusalProvider struct {
	*aiProvider
	platform *slowPlatform
	cancel   context.CancelFunc
	status   int
	posted   atomic.Bool
	reads    atomic.Int32
	refused  atomic.Int32
}

func (p *versionRefusalProvider) Configure(ctx context.Context, req pfw.ConfigureRequest, resp *pfw.ConfigureResponse) {
	p.aiProvider.Configure(ctx, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	meta, ok := resp.ResourceData.(*Meta)
	if !ok {
		p.platform.t.Fatalf("configure returned resource data %T, want *Meta", resp.ResourceData)
	}
	client, err := k0rdent.NewClientWithResponses("http://127.0.0.1", k0rdent.WithHTTPClient(p))
	if err != nil {
		p.platform.t.Fatal(err)
	}
	meta.Client = client
	meta.Wait.OwnedVPCWindow = 0
}

func (p *versionRefusalProvider) Do(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	p.platform.handler().ServeHTTP(rec, req)
	resp := rec.Result()
	if req.Method == http.MethodPost && resp.StatusCode == http.StatusCreated {
		p.posted.Store(true)
		p.platform.set("active")
	}
	if req.Method != http.MethodGet || !p.posted.Load() {
		return resp, nil
	}
	if strings.HasSuffix(req.URL.Path, "/"+p.platform.id) {
		p.reads.Add(1)
		return resp, nil
	}
	if p.reads.Load() < 2 {
		return resp, nil
	}
	switch {
	case strings.Contains(req.URL.Path, "/versions/"):
		_ = resp.Body.Close()
		p.refused.Add(1)
		refusal := httptest.NewRecorder()
		writeTestError(p.platform.t, refusal, p.status, "the cluster type version read was refused")
		return refusal.Result(), nil
	case strings.HasSuffix(req.URL.Path, "/vpcs"):
		raw, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			return nil, err
		}
		resp.Body = &cutBody{half: bytes.NewReader(raw[:len(raw)/2]), cancel: p.cancel}
	}
	return resp, nil
}

func TestToleratedVersionRefusalLeavesFinalReadInterruptible(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"version403-cut", http.StatusForbidden},
		{"version404-cut", http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			platform := hardwarePlatform(t, "cluster")
			platform.body["clusterType"] = "/v1/regions/test/compute/cluster-types/test/versions/7f8a7a51-3a3b-4a52-8a57-4b0d9a7cbb01"
			p := &versionRefusalProvider{
				aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))},
				platform:   platform, cancel: cancel, status: tc.status,
			}
			config := finalReadKinds["cluster"].config(t, false)
			run := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, config, map[string]string{"create": "5s"}, p)
			null := tftypes.NewValue(run.obj, nil)
			got := finalReadOutcomeOf(t, run.apply(ctx, null, run.plan(null, nil)))
			if p.refused.Load() != 1 || ctx.Err() == nil {
				t.Fatalf("expected one version refusal and a canceled VPC read, got %d refusals and context error %v", p.refused.Load(), ctx.Err())
			}
			if !got.keptUnsettled() || !containsInterruptedRead(got.diags) {
				t.Fatalf("expected an interrupted final read that keeps the cluster unsettled, got %+v", got)
			}
		})
	}
}

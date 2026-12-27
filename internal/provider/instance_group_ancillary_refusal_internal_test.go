package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	pfw "github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// ancillaryRefusalProvider serves the platform, and answers the first VPC list
// after the group's final readback with a complete 403, optionally stopping
// the run as the provider reads the end of that body.
type ancillaryRefusalProvider struct {
	*aiProvider
	platform *slowPlatform
	cancel   context.CancelFunc
	stop     bool
	posted   atomic.Bool
	reads    atomic.Int32
	refused  atomic.Int32
}

func (p *ancillaryRefusalProvider) Configure(ctx context.Context, req pfw.ConfigureRequest, resp *pfw.ConfigureResponse) {
	p.aiProvider.Configure(ctx, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	meta, ok := resp.ResourceData.(*Meta)
	if !ok {
		p.platform.t.Fatalf("configured resource data is %T, want *Meta", resp.ResourceData)
	}
	client, err := k0rdent.NewClientWithResponses("http://127.0.0.1", k0rdent.WithHTTPClient(p))
	if err != nil {
		p.platform.t.Fatal(err)
	}
	meta.Client = client
	meta.Wait.OwnedVPCWindow = 0
}

func (p *ancillaryRefusalProvider) Do(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	p.platform.handler().ServeHTTP(rec, req)
	resp := rec.Result()
	if req.Method == http.MethodPost && resp.StatusCode == http.StatusCreated {
		p.posted.Store(true)
		p.platform.set("active")
		return resp, nil
	}
	if !p.posted.Load() || req.Method != http.MethodGet {
		return resp, nil
	}
	if strings.HasSuffix(req.URL.Path, "/"+p.platform.id) {
		p.reads.Add(1)
		return resp, nil
	}
	if p.reads.Load() >= 2 && strings.Contains(req.URL.Path, "vpcs") && p.refused.Add(1) == 1 {
		r := httptest.NewRecorder()
		writeTestError(p.platform.t, r, http.StatusForbidden, "the VPC list was refused")
		refusal := r.Result()
		if p.stop {
			refusal.Body = &stopAtBodyEnd{ReadCloser: refusal.Body, cancel: p.cancel}
		}
		return refusal, nil
	}
	return resp, nil
}

func createInstanceGroupWithAncillaryRefusal(t *testing.T, stop bool) (finalReadOutcome, int32, bool) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &ancillaryRefusalProvider{aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))},
		platform: hardwarePlatform(t, "instance group"), cancel: cancel, stop: stop}
	k := pendingKinds()["instance group"]
	config := k.plan(t, k.build(&Meta{}))
	run := newProtocolRunWithProvider(t, "http://127.0.0.1", instanceGroupResourceSuffix, config, map[string]string{"create": "5s"}, p)
	null := tftypes.NewValue(run.obj, nil)
	got := run.apply(ctx, null, run.plan(null, nil))
	return finalReadOutcomeOf(t, got), p.refused.Load(), ctx.Err() != nil
}

// A complete 403 on the instance group's VPC lookup, after the group's own
// final read answered active, with the run stopped at the end of that body.
func TestInstanceGroupFinalAncillaryRefusalAtStopIsConclusive(t *testing.T) {
	live, n1, c1 := createInstanceGroupWithAncillaryRefusal(t, false)
	stopped, n2, c2 := createInstanceGroupWithAncillaryRefusal(t, true)
	if n1 != 1 || c1 || n2 != 1 || !c2 {
		t.Fatalf("expected one refusal in each run, with only the second canceled: live=%d/%t stopped=%d/%t", n1, c1, n2, c2)
	}
	if !strings.Contains(live.diags, "ERROR: Could not list the VPCs: The platform answered 403 Forbidden.") {
		t.Fatalf("expected the uninterrupted readback to report the VPC refusal: %+v", live)
	}
	if stopped != live {
		t.Errorf("the canceled readback differed from the uninterrupted one:\nlive: %+v\nstopped: %+v", live, stopped)
	}
}

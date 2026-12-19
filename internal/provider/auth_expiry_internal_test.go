package provider

import (
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
)

const fakeBearerLifetime = time.Second

func TestGroupLifecycleOutlastsBearerTokens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api, run := groupWithExpiringBearer(t, false)
		original := run("before")
		empty := tftypes.NewValue(original.obj, nil)
		start := time.Now()
		created := original.apply(t.Context(), empty, original.plan(empty, nil))
		api.checkWrite(t, http.MethodPost, start, 2, created)

		changed := run("after")
		start = time.Now()
		updated := changed.apply(t.Context(), created.state, changed.plan(created.state, created.private))
		api.checkWrite(t, http.MethodPatch, start, 3, updated)

		start = time.Now()
		deleted := changed.destroy(updated.state, updated.private)
		api.checkWrite(t, http.MethodDelete, start, 4, deleted)
		if !deleted.state.IsNull() {
			t.Fatalf("delete left state %v; minted %d times", deleted.state, api.mints)
		}
	})
}

func TestAppliedGroupCreate401IsNotResent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api, run := groupWithExpiringBearer(t, true)
		config := run("before")
		empty := tftypes.NewValue(config.obj, nil)
		created := config.apply(t.Context(), empty, config.plan(empty, nil))
		errs := diagnosticErrors(created.diags)
		if len(errs) != 1 || !strings.Contains(errs[0], "401") || api.writes[http.MethodPost] != 1 {
			t.Fatalf("applied create with a 401: %v, sends: %v", errs, api.writes)
		}
		if !api.appliedCreate {
			t.Fatal("the fake did not apply the create before the injected 401")
		}
	})
}

type expiringBearerAPI struct {
	fake          *fake.Transport
	loseAnswer    bool
	appliedCreate bool
	mints         int
	expiresAt     time.Time
	expired       int
	writes        map[string]int
}

func (a *expiringBearerAPI) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := a.fake.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	if req.URL.Path == "/v1/regions/global/auth/token" && resp.StatusCode == http.StatusOK {
		a.mints++
		a.expiresAt = time.Now().Add(fakeBearerLifetime)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		a.expired++
	}
	if !strings.Contains(req.URL.Path, "/compute/instance-groups") || req.Method == http.MethodGet {
		return resp, nil
	}
	a.writes[req.Method]++
	if a.loseAnswer && req.Method == http.MethodPost && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		// The fake applied the create. Return a 401 at the gateway.
		a.appliedCreate = true
		resp.StatusCode, resp.Status = http.StatusUnauthorized, "401 Unauthorized"
	}
	// The write was authenticated before the token expired. Deliver its
	// answer after expiry so subsequent requests must authenticate again.
	if remaining := time.Until(a.expiresAt); remaining > 0 {
		<-time.After(remaining)
	}
	return resp, nil
}

func (a *expiringBearerAPI) checkWrite(t *testing.T, method string, start time.Time, wantMints int, result applied) {
	t.Helper()
	if errs := diagnosticErrors(result.diags); len(errs) != 0 ||
		a.writes[method] != 1 || a.expired != 0 || a.mints != wantMints {
		t.Fatalf("%s: elapsed %s, mints %d, sends %v, expired bearer refusals %d, diagnostics %v",
			method, time.Since(start), a.mints, a.writes, a.expired, errs)
	}
	t.Logf("%s took %s with a %s bearer, %d cumulative mints and one write", method, time.Since(start), fakeBearerLifetime, a.mints)
}

func groupWithExpiringBearer(t *testing.T, loseAnswer bool) (*expiringBearerAPI, func(string) *protocolRun) {
	t.Helper()
	f, err := fake.New(fake.Options{TokenLifetime: fakeBearerLifetime})
	if err != nil {
		t.Fatal(err)
	}
	api := &expiringBearerAPI{fake: f, loseAnswer: loseAnswer, writes: map[string]int{}}
	id, secret := f.ServiceAccount()
	client, err := k0rdent.New(f.Endpoint(), k0rdent.WithTransport(api),
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil)))
	if err != nil {
		t.Fatal(err)
	}
	meta := &Meta{Client: client, Endpoint: f.Endpoint(), Region: "us-texas-1", Project: "demo",
		Wait: waitConfig{Interval: time.Millisecond, Timeout: 10 * time.Second}}
	pool := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"size": tftypes.Number}}
	counts := map[string]tftypes.Value{"gpu-workers": tftypes.NewValue(pool, map[string]tftypes.Value{"size": tftypes.NewValue(tftypes.Number, 1)})}
	return api, func(name string) *protocolRun {
		return newProtocolRunWithProvider(t, f.Endpoint(), instanceGroupResourceSuffix, map[string]tftypes.Value{
			"id": str("live-bearer"), "cluster_type": str(testHeadRef), "display_name": str(name),
			"node_pool": tftypes.NewValue(tftypes.Map{ElementType: pool}, counts),
		}, nil, inProcessGroupProvider{aiProvider: &aiProvider{}, meta: meta})
	}
}

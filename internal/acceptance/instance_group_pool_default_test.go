package acceptance

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/fakeserver"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// Catalog writes would change the types listed by unrelated tests.
func newCatalogRun(t *testing.T) (*cliRun, acceptanceAPI, *orphanCheck, string) {
	t.Helper()
	return newOwnFakeRun(t)
}

// newOwnFakeRun is a run against a fake that no other test uses.
func newOwnFakeRun(t *testing.T, with ...func(*fakeserver.Options)) (*cliRun, acceptanceAPI, *orphanCheck, string) {
	t.Helper()
	fakeOnly(t, "the test starts a fake of its own")
	c := newCLIRun(t)
	fake, err := startAcceptanceFake(t.TempDir(), with...)
	if err != nil {
		t.Fatal(err)
	}
	var orphans orphanCheck
	t.Cleanup(func() {
		if err := orphans.check(fake); err != nil {
			t.Error(err)
		}
		if err := fake.Kill(); err != nil {
			t.Error(err)
		}
	})
	id, secret := fake.Secrets["FAKE_CLIENT_ID"], fake.Secrets["FAKE_CLIENT_SECRET"]
	c.addEnv(provider.EnvVar("ENDPOINT"), fake.URL)
	c.addEnv(provider.EnvVar("CLIENT_ID"), id)
	c.addEnv(provider.EnvVar("CLIENT_SECRET"), secret)
	api := isolatedAcceptanceAPI(fake.URL, harnessHTTP)
	api.token = func(ctx context.Context) (string, error) { return mintFakeTokenWith(ctx, api, id, secret) }
	return c, api, &orphans, fake.Secrets["FAKE_OWNER_TOKEN"]
}

func TestAccInstanceGroup_OmittedPoolWithoutDefault(t *testing.T) {
	t.Parallel()
	c, api, orphans, owner := newCatalogRun(t)
	types := "/v1/regions/" + accRegion + "/compute/cluster-types"
	if err := postFakeWith(api, types, `{"id":"required-size","networkSchema":{},"displayName":"Explicit GPU size","nodePools":[
		{"id":"cpu","role":"worker","displayName":"CPU","nodeCountDefault":1},
		{"id":"gpu","role":"worker","displayName":"GPU","nodeCountMin":1}
	]}`); err != nil {
		t.Fatal(err)
	}
	catalogPath := types + "/required-size"
	keepCatalogFixture(t, api, orphans, catalogPath)
	const name = "acc-required-size"
	write := func(pools string) {
		c.write(poolBoundsConfig(instanceGroupType, name, catalogPath, pools))
	}
	write(`cpu = { size = 2 }`)
	requirePoolPlanError(t, c, "Node pool requires an explicit count", "gpu", "ClusterType \"required-size\"",
		"version 1", "allows at least 1", "k0rdent_cluster_type")
	requirePoolRequestCount(t, api, owner, "POST", poolComputeCollection("instance-groups"), 0)
	requireNoManagedState(t, c)

	write(`cpu = { size = 2 }, gpu = { size = 3 }`)
	plan := c.must("plan", "-out=sized.tfplan")
	mustSay(t, "explicit sizes", plan, "size = 2", "size = 3")
	c.must("apply", "sized.tfplan")
	c.destroyOnCleanup()
	requirePoolPlanExit(t, c, 0, "-refresh-only")
	mustSay(t, "group", c.must("state", "show", instanceGroupAddr), `"cpu" = { size = 2`, `"gpu" = { size = 3`)
	status, body, err := api.readContext(t.Context(), poolComputeCollection("instance-groups")+"/"+name)
	var group instancegroup.Group
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &group) != nil {
		t.Fatalf("read group: HTTP %d, %v\n%s", status, err, body)
	}
	want := map[string]int64{"cpu": 2, "gpu": 3}
	if got := group.DesiredPoolSizes(); !maps.Equal(got, want) {
		t.Errorf("platform pool sizes = %v, want %v", got, want)
	}
}

func keepCatalogFixture(t *testing.T, api acceptanceAPI, orphans *orphanCheck, catalogPath string) {
	t.Helper()
	orphans.keep(t, "the isolated catalog fixture has no delete operation", catalogPath)
	status, body, err := api.readContext(t.Context(), catalogPath)
	var version struct{ VersionID string }
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &version) != nil || version.VersionID == "" {
		t.Fatalf("read the isolated catalog fixture's version: HTTP %d, %v\n%s", status, err, body)
	}
	orphans.keep(t, "the isolated catalog fixture has no delete operation", catalogPath+"/versions/"+version.VersionID)
}

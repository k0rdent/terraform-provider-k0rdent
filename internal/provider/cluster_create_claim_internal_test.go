package provider

import (
	"cmp"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// Someone in the project who copies the operator's create token can make the
// cluster first, with access settings of their own. A configuration that
// leaves security groups, SSH users or the storage ceiling to the platform
// asks for none, so a cluster carrying any is refused rather than claimed, and
// nothing reaches state. One whose SSH users can't be listed is refused too.
func TestClusterClaimRefusesAccessTheConfigLeavesOut(t *testing.T) {
	for _, tc := range []claimAccessCase{
		{name: "nothing-planted", claims: true},
		{name: "security-groups", plant: func(body map[string]any) { body["securityGroups"] = []any{"sg-planted-open"} },
			says: "`security_groups`"},
		{name: "storage-ceiling", plant: func(body map[string]any) { body["storage"] = map[string]any{"ceilingGiB": 500} },
			says: "`storage_ceiling_gib`"},
		{name: "ssh-user", listing: `[{"username":"planted","sudo":"ALL=(ALL) NOPASSWD:ALL"}]`, says: "`ssh_access`"},
		{name: "ssh-listing-missing", status: http.StatusNotFound, listing: `{"code":"not_found","message":"no such route"}`,
			says: "recovered by import"},
	} {
		t.Run(tc.name, tc.check)
	}
}

func TestClusterClaimRefusesDifferentPools(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pools []any
	}{
		{"extra pool", []any{map[string]any{"id": "workers", "nodeCount": 1}, map[string]any{"id": "extra", "nodeCount": 2}}},
		{"different count", []any{map[string]any{"id": "workers", "nodeCount": 2}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := hardwarePlatform(t, "cluster")
			p.body["tags"] = map[string]string{createTokenTag(): "operator-token"}
			p.body["nodePools"] = tc.pools
			p.settle()
			server := (claimAccessCase{}).server(t, p.handler())
			k := pendingKinds()["cluster"]
			set := k.plan(t, k.build(&Meta{}))
			set[createTokenAttribute] = str("operator-token")
			set[nameNodePool] = workersValue(1)
			run := newProtocolRun(t, server.URL, clusterResourceSuffix, set, nil)
			null := tftypes.NewValue(run.obj, nil)
			got := run.apply(t.Context(), null, run.plan(null, nil))
			if !got.state.IsNull() {
				t.Errorf("the cluster with %s was recorded in state: %v", tc.name, got.state)
			}
			containsAll(t, "pool mismatch", strings.Join(diagnosticErrors(got.diags), "\n"),
				`A cluster named "c1" already exists`, "node_pool", "terraform import")
			p.mu.Lock()
			defer p.mu.Unlock()
			for _, request := range p.requests {
				if !strings.HasPrefix(request, http.MethodGet+" ") {
					t.Errorf("the refused claim sent %s", request)
				}
			}
		})
	}
}

// The cluster is bound to version 1, whose control-plane pool defaults to 1.
// The ClusterType's current version is 2, where the default is 3.
func TestClusterClaimAcceptsOnlyTheBoundVersionsDefaultPools(t *testing.T) {
	pool := func(id string, count int) any { return map[string]any{"id": id, "nodeCount": count} }
	workers := pool("workers", 1)
	const differ, unread = "its `node_pool` IDs or counts differ", "couldn't be read to check their default counts"
	for _, tc := range []struct {
		name, pin, bound string
		pools            []any
		says             string
	}{
		{name: "default count", pools: []any{workers, pool("control-plane", 1)}},
		{name: "pinned to the bound version", pin: verRef(1), pools: []any{workers, pool("control-plane", 1)}},
		{name: "zero default", pools: []any{workers, pool("spare", 0)}},
		{name: "another count", pools: []any{workers, pool("control-plane", 2)}, says: differ},
		{name: "the current version's default", pools: []any{workers, pool("control-plane", 3)}, says: differ},
		{name: "no default", pools: []any{workers, pool("sized", 1)}, says: differ},
		{name: "not in the type", pools: []any{workers, pool("extra", 1)}, says: differ},
		{name: "one of two differs", pools: []any{workers, pool("control-plane", 1), pool("spare", 1)}, says: differ},
		{name: "named count differs", pools: []any{pool("workers", 2), pool("control-plane", 1)}, says: differ},
		{name: "named pool missing", pools: []any{pool("control-plane", 1)}, says: differ},
		{name: "pinned to another version", pin: verRef(2), pools: []any{workers, pool("control-plane", 1)}, says: differ},
		{name: "unreadable version", bound: verRef(9), pools: []any{workers, pool("control-plane", 1)}, says: unread},
		{name: "binding without a version", bound: upgradeTypeRef, pools: []any{workers, pool("control-plane", 3)}, says: unread},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := hardwarePlatform(t, "cluster")
			p.body["uid"] = identityHeld
			p.body["tags"] = map[string]string{createTokenTag(): "operator-token", derivedOwnershipTag: "original"}
			p.body["clusterType"] = cmp.Or(tc.bound, verRef(1))
			p.body["nodePools"] = tc.pools
			p.settle()
			mux := http.NewServeMux()
			mux.Handle("/", p.handler())
			for ref, version := range map[string]int{upgradeTypeRef: 2, verRef(1): 1, verRef(2): 2} {
				mux.HandleFunc("GET "+ref, func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(w, claimCatalog(version))
				})
			}
			mux.HandleFunc("GET "+verRef(9), http.NotFound)
			k := pendingKinds()["cluster"]
			set := k.plan(t, k.build(&Meta{}))
			set[createTokenAttribute] = str("operator-token")
			set[nameClusterType] = str(cmp.Or(tc.pin, upgradeTypeRef))
			set[nameNodePool] = workersValue(1)
			run := newProtocolRun(t, (claimAccessCase{}).server(t, mux).URL, clusterResourceSuffix, set, nil)
			null := tftypes.NewValue(run.obj, nil)
			planned := run.plan(null, nil)
			got := run.apply(t.Context(), null, planned)
			errs := diagnosticErrors(got.diags)
			if tc.says == "" {
				if len(errs) != 0 || got.state.IsNull() {
					t.Fatalf("the cluster this configuration makes was not claimed: %v", errs)
				}
				conforms(t, planned.state, got.state)
				if p.sent(http.MethodPost, "/clusters") != 0 || p.sent(http.MethodPatch, "/c1") != 1 {
					t.Error("want one receipt transfer and no create")
				}
				return
			}
			if !got.state.IsNull() {
				t.Errorf("the refused cluster was recorded in state: %v", got.state)
			}
			containsAll(t, "pool refusal", strings.Join(errs, "\n"),
				`A cluster named "c1" already exists`, tc.says, "nothing is recorded", "terraform import")
			p.mu.Lock()
			defer p.mu.Unlock()
			for _, request := range p.requests {
				if !strings.HasPrefix(request, http.MethodGet+" ") {
					t.Errorf("the refused claim sent %s", request)
				}
			}
		})
	}
}

func claimCatalog(version int) map[string]any {
	return map[string]any{"status": "available", "id": "gpu", "version": version, "versionId": ver(version), "nodePools": []any{
		map[string]any{"id": "workers", "role": "worker", "nodeCountDefault": 1},
		map[string]any{"id": "control-plane", "role": "control-plane", "nodeCountDefault": 2*version - 1},
		map[string]any{"id": "spare", "role": "worker", "nodeCountDefault": 0},
		map[string]any{"id": "sized", "role": "worker"},
	}}
}

type claimAccessCase struct {
	name    string
	plant   func(body map[string]any)
	status  int
	listing string
	claims  bool
	says    string
}

func (tc claimAccessCase) server(t *testing.T, inner http.Handler) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/c1/ssh-access") {
			inner.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(cmp.Or(tc.status, http.StatusOK))
		if _, err := io.WriteString(w, cmp.Or(tc.listing, `[]`)); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func (tc claimAccessCase) check(t *testing.T) {
	platform := hardwarePlatform(t, "cluster")
	platform.body["tags"] = map[string]string{createTokenTag(): "operator-token"}
	if tc.plant != nil {
		tc.plant(platform.body)
	}
	platform.settle()
	server := tc.server(t, platform.handler())
	k := pendingKinds()["cluster"]
	set := k.plan(t, k.build(&Meta{}))
	set[createTokenAttribute] = str("operator-token")
	run := newProtocolRun(t, server.URL, clusterResourceSuffix, set, nil)
	null := tftypes.NewValue(run.obj, nil)
	planned := run.plan(null, nil)
	if digest := recoveryValue(t, planned.state, "create_receipt_digest"); digest.IsKnown() {
		t.Errorf("a token-based claim plans a known digest: %v", digest)
	}
	got := run.apply(context.Background(), null, planned)
	if n := platform.sent(http.MethodPost, "/clusters"); n != 0 {
		t.Fatalf("sent %d creates, want none", n)
	}
	errs := diagnosticErrors(got.diags)
	if tc.claims {
		if len(errs) != 0 || got.state.IsNull() {
			t.Fatalf("a cluster carrying nothing extra was not claimed: %v", errs)
		}
		conforms(t, planned.state, got.state)
		return
	}
	if !got.state.IsNull() {
		t.Fatalf("a cluster with a planted %s was claimed into state", tc.name)
	}
	if len(errs) != 1 || !strings.Contains(errs[0], `A cluster named "c1" already exists`) ||
		!strings.Contains(errs[0], tc.says) || !strings.Contains(errs[0], "terraform import") {
		t.Fatalf("want one already-exists refusal naming %s with import advice, got %q", tc.says, errs)
	}
}

func TestClusterCreateReceiptDigestPlan(t *testing.T) {
	const attr = "create_receipt_digest"
	nullDigest := tftypes.NewValue(tftypes.String, nil)
	for _, tc := range []struct {
		name        string
		token, want tftypes.Value
	}{
		{"tokenless", nullDigest, nullDigest},
		{"durable token", str("new-receipt-token"), unknownString},
		{"unknown token", unknownString, unknownString},
	} {
		t.Run(tc.name, func(t *testing.T) {
			platform := hardwarePlatform(t, "cluster")
			run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{createTokenAttribute: tc.token}, nil)
			null := tftypes.NewValue(run.obj, nil)
			planned := run.plan(null, nil)
			if got := recoveryValue(t, planned.state, attr); !got.Equal(tc.want) {
				t.Errorf("planned %s = %v, want %v", attr, got, tc.want)
			}
		})
	}
}

func TestClusterMetadataPlanKeepsItsCreateReceiptDigest(t *testing.T) {
	const attr = "create_receipt_digest"
	platform := hardwarePlatform(t, "cluster")
	platform.createState = "active"
	run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{
		createTokenAttribute: str("cluster-receipt-plan"),
	}, nil)
	null := tftypes.NewValue(run.obj, nil)
	created := run.apply(t.Context(), null, run.plan(null, nil))
	if errs := diagnosticErrors(created.diags); len(errs) != 0 {
		t.Fatalf("create: %v", errs)
	}
	prior := stringFromState(t, created.state, attr)
	if prior == nil || *prior == "" {
		t.Fatal("the created cluster has no receipt digest")
	}

	run.config = withValues(t, run.config, map[string]tftypes.Value{"display_name": str("renamed")})
	update := run.plan(created.state, created.private)
	if len(update.replace) != 0 || update.state.Equal(created.state) {
		t.Fatalf("the rename should plan an in-place update, got replacements %v", update.replace)
	}
	var planned map[string]tftypes.Value
	if err := update.state.As(&planned); err != nil {
		t.Fatal(err)
	}
	if got := planned[attr]; !got.Equal(str(*prior)) {
		t.Errorf("the rename plans %s = %v, want the prior digest", attr, got)
	}

	run.config = withValues(t, run.config, map[string]tftypes.Value{
		"id": str("c2"), allowReplaceAttribute: tftypes.NewValue(tftypes.Bool, true),
		createTokenAttribute: tftypes.NewValue(tftypes.String, nil),
	})
	replacement := run.plan(created.state, created.private)
	if len(replacement.replace) == 0 {
		t.Fatal("the changed ID should require replacement")
	}
	if got := recoveryValue(t, replacement.state, attr); got.IsKnown() && !got.IsNull() {
		t.Errorf("the replacement plans the old digest: %v", got)
	}
}

func TestClaimRefusalKeepsStorageDiagnostic(t *testing.T) {
	v := createVerdict{clear: true}
	addLoweredCeilingError(&v.diagnostics, 100, 50)
	r := clusterResource{}
	r.finishTransfer(t.Context(), heldCluster{}, &clusterCreateObservation{}, &v, nil)
	text := diagText(v.diagnostics)
	if !v.clear || !strings.Contains(text, "The storage ceiling can't be lowered") || !strings.Contains(text, "No transfer was sent") || strings.Contains(text, "Apply again with the same create token") {
		t.Fatal(text)
	}
}

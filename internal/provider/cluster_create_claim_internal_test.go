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

// TestClusterTakeoverShowsWhatTheConfigLeavesOut checks that takeover
// preserves security groups, SSH users, and storage omitted from the
// configuration. The next refresh must record those settings.
func TestClusterTakeoverShowsWhatTheConfigLeavesOut(t *testing.T) {
	for _, tc := range []claimAccessCase{
		{name: "nothing-planted"},
		{name: "security-groups", plant: func(body map[string]any) { body["securityGroups"] = []any{"sg-planted-open"} },
			attribute: nameSecurityGroups, shows: "sg-planted-open"},
		{name: "storage-ceiling", plant: func(body map[string]any) { body["storage"] = map[string]any{"ceilingGiB": 500} },
			attribute: nameStorageCeiling, shows: "500"},
		{name: "ssh-user", listing: `[{"username":"planted","sudo":"ALL=(ALL) NOPASSWD:ALL"}]`, attribute: nameSSHAccess, shows: "planted"},
		{name: "ssh-listing-missing", status: http.StatusNotFound, listing: `{"code":"not_found","message":"no such route"}`},
	} {
		t.Run(tc.name, tc.check)
	}
}

// TestClusterTakeoverComparesConfiguredPools checks that takeover preserves
// omitted pools and resizes configured pools as needed. It mustn't save a row
// until the counts match.
func TestClusterTakeoverComparesConfiguredPools(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pools []any
		scale bool
	}{
		{"extra pool", []any{map[string]any{"id": "workers", "nodeCount": 1}, map[string]any{"id": "extra", "nodeCount": 2}}, false},
		{"different count", []any{map[string]any{"id": "workers", "nodeCount": 2}}, true},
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
			errs := diagnosticErrors(got.diags)
			if got.state.IsNull() != tc.scale || (len(errs) != 0) != tc.scale {
				t.Errorf("row saved = %t with errors %q, want %t", !got.state.IsNull(), errs, !tc.scale)
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			var sent []string
			for _, request := range p.requests {
				if !strings.HasPrefix(request, http.MethodGet+" ") {
					sent = append(sent, request)
				}
			}
			if scaled := len(sent) == 1 && strings.Contains(sent[0], "scale"); scaled != tc.scale || !tc.scale && len(sent) != 0 {
				t.Errorf("the takeover sent %q, want one scale = %t", sent, tc.scale)
			}
		})
	}
}

// The cluster is bound to version 1, whose control-plane pool defaults to 1.
// The ClusterType's current version is 2, where the default is 3.
// Pools beyond the configured ones never stop a takeover, whatever the version's
// defaults are. A configured pool or version that differs is an open change.
func TestClusterTakeoverIgnoresPoolsTheConfigLeavesOut(t *testing.T) {
	pool := func(id string, count int) any { return map[string]any{"id": id, "nodeCount": count} }
	workers := pool("workers", 1)
	for _, tc := range []struct {
		name, pin, bound string
		pools            []any
		says             string
	}{
		{name: "default count", pools: []any{workers, pool("control-plane", 1)}},
		{name: "pinned to the bound version", pin: verRef(1), pools: []any{workers, pool("control-plane", 1)}},
		{name: "zero default", pools: []any{workers, pool("spare", 0)}},
		{name: "another count", pools: []any{workers, pool("control-plane", 2)}},
		{name: "the current version's default", pools: []any{workers, pool("control-plane", 3)}},
		{name: "no default", pools: []any{workers, pool("sized", 1)}},
		{name: "not in the type", pools: []any{workers, pool("extra", 1)}},
		{name: "one of two differs", pools: []any{workers, pool("control-plane", 1), pool("spare", 1)}},
		{name: "named count differs", pools: []any{pool("workers", 2), pool("control-plane", 1)}, says: "Could not scale the cluster"},
		{name: "named pool missing", pools: []any{pool("control-plane", 1)}, says: "Cannot confirm the live pool count"},
		{name: "pinned to another version", pin: verRef(2), pools: []any{workers, pool("control-plane", 1)}, says: "Could not list the cluster type's versions"},
		{name: "unreadable version", bound: verRef(9), pools: []any{workers, pool("control-plane", 1)}},
		{name: "binding without a version", bound: upgradeTypeRef, pools: []any{workers, pool("control-plane", 3)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := hardwarePlatform(t, "cluster")
			p.body["uid"] = identityHeld
			p.body["tags"] = map[string]string{createTokenTag(): "operator-token"}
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
				if p.sent(http.MethodPost, "/clusters") != 0 || p.sent(http.MethodPatch, "/c1") != 0 {
					t.Error("the takeover sent a create or a change with no setting open")
				}
				return
			}
			if !got.state.IsNull() {
				t.Errorf("a takeover that stopped was recorded in state: %v", got.state)
			}
			containsAll(t, "open change", strings.Join(errs, "\n"), tc.says)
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
	// attribute shows what was planted after the next refresh.
	attribute, shows string
}

func (tc claimAccessCase) server(t *testing.T, inner http.Handler) *httptest.Server {
	server := httptest.NewServer(tc.handler(t, inner))
	t.Cleanup(server.Close)
	return server
}

func (tc claimAccessCase) handler(t *testing.T, inner http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/c1/ssh-access") {
			inner.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(cmp.Or(tc.status, http.StatusOK))
		if _, err := io.WriteString(w, cmp.Or(tc.listing, `[]`)); err != nil {
			t.Error(err)
		}
	})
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
	got := run.apply(context.Background(), null, planned)
	if n := platform.sent(http.MethodPost, "/clusters"); n != 0 {
		t.Fatalf("sent %d creates, want none", n)
	}
	if n := platform.sent(http.MethodPatch, "") + platform.sent(http.MethodDelete, ""); n != 0 {
		t.Errorf("sent %d changes, want none: %v", n, platform.requests)
	}
	if errs := diagnosticErrors(got.diags); len(errs) != 0 || got.state.IsNull() {
		t.Fatalf("the cluster was not taken over: %v", errs)
	}
	conforms(t, planned.state, got.state)
	if tc.attribute == "" {
		return
	}
	refreshed, _ := run.read(got.state, got.private)
	if shown := recoveryValue(t, refreshed, tc.attribute); !strings.Contains(shown.String(), tc.shows) {
		t.Errorf("`%s` in state is %s, want it to show %q", tc.attribute, shown, tc.shows)
	}
}

// TestClaimRefusalKeepsStorageDiagnostic checks that a rejected takeover
// explains the storage conflict without suggesting a retry with
// the same configuration.
func TestClaimRefusalKeepsStorageDiagnostic(t *testing.T) {
	v := createVerdict{clear: true}
	addLoweredCeilingError(&v.diagnostics, 100, 50)
	v = finishTakeover(t.Context(), v, nil)
	text := diagText(v.diagnostics)
	if !v.clear || !strings.Contains(text, "The storage ceiling can't be lowered") || strings.Contains(text, "Apply again with the same create token") {
		t.Fatal(text)
	}
}

// A takeover may lower a pool only from the count it read when it found the
// cluster. Here somebody resizes the pool right before the takeover's last
// read, so the lower count isn't sent and no row is saved.
func TestClusterTakeoverKeepsAPoolResizedInTheMeantime(t *testing.T) {
	reads, text := takeOverPoolOfTwo(t, 0)
	if reads < 2 {
		t.Fatalf("the takeover sent its scale after %d reads and said %q", reads, text)
	}
	sentAfter, text := takeOverPoolOfTwo(t, reads)
	if sentAfter != 0 {
		t.Errorf("the takeover sent a scale after somebody resized the pool")
	}
	containsAll(t, "refusal", text, `node pool "workers" changed since the plan`)
}

// takeOverPoolOfTwo attempts to reduce a pool from two workers to one during
// takeover. Starting at read resizedAt, the fake reports four workers. The
// function returns the number of reads before the resize request (0 if none
// was sent) and any errors. The fake never completes a resize, so
// neither case saves a row.
func takeOverPoolOfTwo(t *testing.T, resizedAt int) (int, string) {
	t.Helper()
	p := hardwarePlatform(t, "cluster")
	p.body["tags"] = map[string]string{createTokenTag(): "operator-token"}
	p.body["nodePools"] = []any{map[string]any{"id": "workers", "nodeCount": 2}}
	p.settle()
	server := (claimAccessCase{}).server(t, p.handler())
	k := pendingKinds()["cluster"]
	set := k.plan(t, k.build(&Meta{}))
	set[createTokenAttribute] = str("operator-token")
	set[nameNodePool] = workersValue(1)
	run := newProtocolRun(t, server.URL, clusterResourceSuffix, set, nil)
	null := tftypes.NewValue(run.obj, nil)
	planned := run.plan(null, nil)
	reads, before := 0, 0
	p.setAnswer(func(r *http.Request, body map[string]any) {
		p.mu.Lock()
		defer p.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/scale"):
			before = reads
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+p.id):
			reads++
			if resizedAt > 0 && reads >= resizedAt {
				body["nodePools"] = []any{map[string]any{"id": "workers", "nodeCount": 4}}
			}
		}
	})
	got := run.apply(t.Context(), null, planned)
	p.mu.Lock()
	defer p.mu.Unlock()
	if !got.state.IsNull() {
		t.Errorf("an unfinished takeover saved a row: %v", got.state)
	}
	return before, strings.Join(diagnosticErrors(got.diags), "\n")
}

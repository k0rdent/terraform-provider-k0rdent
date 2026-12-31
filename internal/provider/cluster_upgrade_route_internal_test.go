package provider

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// recordVersionReads serves api and returns its URL with the pinned versions
// read through it so far, in order.
func recordVersionReads(t *testing.T, api *upgradeAPI) (string, func() string) {
	t.Helper()
	inner := api.serve(t)
	var mu sync.Mutex
	reads := []int{}
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, id, ok := strings.Cut(r.URL.Path, "/cluster-types/gpu/versions/"); ok {
			mu.Lock()
			reads = append(reads, versionIndex(id))
			mu.Unlock()
		}
		inner.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	return front.URL, func() string {
		mu.Lock()
		defer mu.Unlock()
		return fmt.Sprint(reads)
	}
}

// A route reads the bound version, then each step in order, and nothing else:
// not a version it skips, none when the version list already settles the
// change, and none past a step it can't read.
func TestARouteReadsOnlyTheVersionsItPassesThrough(t *testing.T) {
	for _, tc := range []struct {
		name, bound, target string
		unreadable          map[int]int
		reads               string
	}{
		{"over a draft", verRef(1), verRef(4), nil, "[1 2 4]"},
		{"backwards", verRef(4), verRef(2), nil, "[]"},
		{"to a draft", verRef(2), verRef(3), nil, "[]"},
		{"past a step it can't read", verRef(1), verRef(5), map[int]int{2: http.StatusForbidden}, "[1 2]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &upgradeAPI{state: "active", workers: 2, versionStatus: tc.unreadable}
			url, reads := recordVersionReads(t, api)
			resp := planUpgrade(t, testClusterMeta(t, url, time.Minute), tc.bound, tc.target, "active")
			if got := reads(); got != tc.reads {
				t.Errorf("version reads = %s, want %s", got, tc.reads)
			}
			unread := hasWarning(resp.Diagnostics, "Could not read that version of the cluster type")
			if resp.Diagnostics.HasError() || unread != (tc.unreadable != nil) {
				t.Errorf("plan: %v", resp.Diagnostics)
			}
		})
	}
}

// The bound version is read for its node pool bounds alone, so a cluster on a
// version with no Kubernetes configuration still plans an upgrade into one
// that has it.
func TestARouteReadsTheBoundVersionForItsBoundsAlone(t *testing.T) {
	server := (&upgradeAPI{bound: 1, state: "active", workers: 2, bmaas: map[int]bool{1: true}}).serve(t)
	resp := planUpgrade(t, testClusterMeta(t, server.URL, time.Minute), verRef(1), verRef(2), "active")
	if resp.Diagnostics.HasError() || !hasWarning(resp.Diagnostics, "This plan upgrades the cluster in 1 step") ||
		hasWarning(resp.Diagnostics, versionRefusal) {
		t.Errorf("plan: %v", resp.Diagnostics)
	}
	if got := planned(t, resp, "kubernetes_version"); got.ValueString() != k8sAt(2) {
		t.Errorf("kubernetes_version planned %v, want %q", got, k8sAt(2))
	}
}

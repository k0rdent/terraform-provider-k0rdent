package fake

import (
	"net/http"
	"net/url"
	"testing"
)

func TestVPCListFiltersByOwner(t *testing.T) {
	s := newState()
	clusterInP(t, s)
	code, other := in(t, s.createCluster, http.MethodPost, "r", "p", nil,
		`{"id":"other","clusterType":"`+inferenceRef+`/versions/`+inferenceV2+`"}`)
	if code != http.StatusCreated {
		t.Fatalf("create second cluster: %d %v", code, other)
	}
	code, group := in(t, s.createInstanceGroup, http.MethodPost, "r", "p", nil, groupSized(2))
	if code != http.StatusCreated {
		t.Fatalf("create instance group: %d %v", code, group)
	}
	clusterUID := url.QueryEscape(other["uid"].(string))
	groupUID := url.QueryEscape(group["uid"].(string))
	for _, tc := range []struct {
		query string
		count int
	}{
		{"", 3},
		{"owner=cluster", 2},
		{"ownerKind=instance_group", 1},
		{"ownerId=" + groupUID, 1},
		{"ownerKind=cluster&ownerId=" + clusterUID, 1},
		{"ownerKind=cluster&ownerId=" + groupUID, 0},
		{"ownerKind=cluster&ownerId=00000000-0000-0000-0000-000000000000", 0},
		{"owner=instance_group&clusterId=" + clusterUID, 0},
	} {
		handler := func(w http.ResponseWriter, r *http.Request) {
			r.URL.RawQuery = tc.query
			s.listVPCs(w, r)
		}
		code, out := in(t, handler, http.MethodGet, "r", "p", nil, "")
		if got := listed(out, "vpcs"); code != http.StatusOK || got != tc.count {
			t.Errorf("list VPCs with %q: HTTP %d with %d VPCs, want HTTP 200 with %d VPCs", tc.query, code, got, tc.count)
		}
	}
}

func TestOwnedVPCListConsumesOnlyItsInjectedEmptyPage(t *testing.T) {
	s := newState()
	clusterInP(t, s)
	_, cluster := in(t, s.getCluster, http.MethodGet, "r", "p", map[string]string{"id": "c"}, "")
	s.emptyOwnedVPCLists = 1

	owned := "clusterId=" + url.QueryEscape(field[string](t, cluster, "uid"))
	for _, check := range []struct {
		query string
		count int
	}{
		{"", 1},
		{owned, 0},
		{owned, 1},
	} {
		code, out := in(t, func(w http.ResponseWriter, r *http.Request) {
			r.URL.RawQuery = check.query
			s.listVPCs(w, r)
		}, http.MethodGet, "r", "p", nil, "")
		if count := listed(out, "vpcs"); code != http.StatusOK || count != check.count {
			t.Fatalf("list VPCs with %q: HTTP %d with %d VPCs, want HTTP 200 with %d", check.query, code, count, check.count)
		}
	}
}

func TestNetworkListFiltersByFabricVPC(t *testing.T) {
	s := newState()
	clusterInP(t, s)
	for _, tc := range []struct {
		vpc   string
		count int
	}{
		{ufoCRName("vpc-c"), 1},
		{"vpc-c", 0},
		{ufoCRName("vpc-other"), 0},
	} {
		handler := func(w http.ResponseWriter, r *http.Request) {
			r.URL.RawQuery = "vpc=" + url.QueryEscape(tc.vpc)
			s.listNetworks(w, r)
		}
		code, out := in(t, handler, http.MethodGet, "r", "p", nil, "")
		if got := listed(out, "networks"); code != http.StatusOK || got != tc.count {
			t.Errorf("list networks for %q: HTTP %d with %d networks, want HTTP 200 with %d networks", tc.vpc, code, got, tc.count)
		}
	}
}

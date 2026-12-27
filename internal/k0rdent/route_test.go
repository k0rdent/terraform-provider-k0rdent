package k0rdent

import "testing"

func TestOperationRouteParamsRefusesDecodedControlCharacters(t *testing.T) {
	t.Parallel()

	route := Operations["getCluster"].Route()
	for _, id := range []string{"cluster%00", "cluster%0a", "cluster%7f"} {
		link := "/v1/regions/r1/projects/p1/compute/clusters/" + id
		if params, ok := route.Params(link); ok {
			t.Errorf("Params(%q) = %v, want a refusal", link, params)
		}
	}

	params, ok := route.Params("/v1/regions/r1/projects/p1/compute/clusters/cluster-1")
	if !ok || params["region"] != "r1" || params["project"] != "p1" || params["id"] != "cluster-1" {
		t.Errorf("valid route params = %v, %t", params, ok)
	}
}

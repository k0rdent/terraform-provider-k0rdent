package provider

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"
)

// A pool URI's segments arrive unescaped, so one that decodes to a dot
// segment or a slash is refused here, as a bare id holding one would be,
// rather than left to the client.
func TestAddressPoolRefHoldsEachSegmentToOne(t *testing.T) {
	region := types.StringValue("test")
	for ref, want := range map[string]bool{
		"/v1/regions/us-oregon-1/networking/address-pools/pool-a": true,
		"pool-a": true,
		"/v1/regions/us-oregon-1/networking/address-pools/%2E%2E": false,
		"/v1/regions/us-oregon-1/networking/address-pools/a%2Fb":  false,
		"/v1/regions/%2E/networking/address-pools/pool-a":         false,
	} {
		gotRegion, gotID, ok := addressPoolRef(ref, region)
		if ok != want {
			t.Errorf("addressPoolRef(%q) = %q, %q, %v, want ok %v", ref, gotRegion, gotID, ok, want)
		}
	}
}

// An address_pool passes only in a form API v1.3.0's parseAddressPoolURI
// takes at create: either path, exactly, with nothing after the id.
func TestAnAddressPoolURIIsExactlyWhatTheAPITakes(t *testing.T) {
	for ref, want := range map[string]bool{
		"/v1/regions/us-texas-1/networking/address-pools/tenant":                        true,
		"/v1/regions/us-texas-1/compute/address-pools/tenant":                           true,
		"/v1/regions/us-texas-1/networking/address-pools/tenant/":                       false,
		"/v1/regions/us-texas-1/networking/address-pools/tenant?x=1":                    false,
		"/v1/regions/us-texas-1/networking/address-pools/tenant#x":                      false,
		"https://api.example.com/v1/regions/us-texas-1/networking/address-pools/tenant": false,
		"tenant": false,
	} {
		if got := isAddressPoolURI(ref); got != want {
			t.Errorf("isAddressPoolURI(%q) = %v, want %v", ref, got, want)
		}
	}
}

// A subnet create waits out a busy pool named in either URI form. The
// compute/ alias used to name nothing to wait on, so a 409 while the pool
// was updating failed the create.
func TestASubnetCreateWaitsOnAPoolInEitherForm(t *testing.T) {
	r := &subnetResource{}
	for _, ref := range []string{
		"/v1/regions/us-texas-1/networking/address-pools/tenant",
		"/v1/regions/us-texas-1/compute/address-pools/tenant",
	} {
		if got := len(r.dependencies(ref)); got != 1 {
			t.Errorf("%s: %d dependencies, want the pool", ref, got)
		}
	}
}

package vpcref_test

import (
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpcref"
)

func TestVPCReferencePreservesScopeAndEscapedSegments(t *testing.T) {
	const base = "/v1/regions/r1/projects/local/networking/vpcs/"
	const remote = "/v1/regions/r1/projects/another/networking/vpcs/peer%2Fblue"
	const prefixed = "https://api.example.test/prefix" + remote + "?view=summary"
	for _, tc := range []struct {
		input string
		uri   string
		want  vpcref.Reference
		ok    bool
	}{
		{"peer", base + "peer", vpcref.Reference{Region: "r1", Project: "local", ID: "peer"}, true},
		{prefixed, prefixed, vpcref.Reference{Region: "r1", Project: "another", ID: "peer/blue"}, true},
		{base + "peer%xx", base + "peer%xx", vpcref.Reference{}, false},
		{base, base, vpcref.Reference{}, false},
		{"/v1/regions/r1/projects/local/networking/networks/peer", "/v1/regions/r1/projects/local/networking/networks/peer", vpcref.Reference{}, false},
	} {
		t.Run(tc.input, func(t *testing.T) {
			if uri := vpcref.ReferenceURI("r1", "local", tc.input); uri != tc.uri {
				t.Errorf("URI = %q, want %q", uri, tc.uri)
			}
			ref, ok := vpcref.ResolveReference("r1", "local", tc.input)
			if ref != tc.want || ok != tc.ok {
				t.Errorf("reference = %+v, %t, want %+v, %t", ref, ok, tc.want, tc.ok)
			}
		})
	}
}

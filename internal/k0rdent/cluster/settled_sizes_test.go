package cluster_test

import (
	"encoding/json"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func TestSettledSizesPreservesFullWidthAndAnExplicitTotal(t *testing.T) {
	const wide = int64(4294967297)
	for _, tc := range []struct {
		name, body string
		total      int64
	}{
		{name: "sum when omitted", body: `{"nodePools":[{"id":"workers","nodeCount":4294967297,"targetNodeCount":3}]}`, total: wide},
		{name: "explicit zero", body: `{"nodeCount":0,"nodePools":[{"id":"workers","nodeCount":4294967297}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var observation cluster.Observation
			if err := json.Unmarshal([]byte(tc.body), &observation); err != nil {
				t.Fatal(err)
			}
			sizes := observation.SettledSizes()
			if sizes.Total != tc.total || sizes.ByID["workers"] != wide {
				t.Fatalf("settled counts = %+v, want total %d and worker count %d", sizes, tc.total, wide)
			}
		})
	}
}

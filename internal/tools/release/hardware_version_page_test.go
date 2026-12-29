package main

import (
	"math"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestAdvanceVersionPageRejectsInvalidPagination(t *testing.T) {
	t.Parallel()
	const clusterType = "chosen"
	const incomplete = "incomplete version list for cluster type " + clusterType
	for _, tc := range []struct {
		name   string
		page   k0rdent.ClusterTypeVersionPage
		offset int32
		want   string
	}{
		{
			name: "unexpected offset on last page",
			page: k0rdent.ClusterTypeVersionPage{Offset: new(int32(1)), TotalCount: new(int64(0))},
			want: "unexpected version page for cluster type " + clusterType,
		},
		{
			name: "empty page before the end",
			page: k0rdent.ClusterTypeVersionPage{TotalCount: new(int64(1))},
			want: incomplete,
		},
		{
			name: "next offset does not fit",
			page: k0rdent.ClusterTypeVersionPage{
				Versions:   []k0rdent.ClusterTypeVersion{{Status: k0rdent.ClusterTypeVersionStatusAvailable}},
				TotalCount: new(int64(math.MaxInt32) + 2),
			},
			offset: math.MaxInt32,
			want:   incomplete,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			offset := tc.offset
			more, err := advanceVersionPage(clusterType, &tc.page, &offset)
			if more || offset != tc.offset || err == nil || err.Error() != tc.want {
				t.Fatalf("got more=%t, offset=%d, error=%v, want false, %d, %q", more, offset, err, tc.offset, tc.want)
			}
		})
	}
}

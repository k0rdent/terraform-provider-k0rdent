package behavior_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

func TestReadOffsetPagesAtThePageLimit(t *testing.T) {
	data := []int{1, 2, 3, 4, 5, 6, 7}
	for _, test := range []struct {
		name        string
		rows        int32
		total       *int64
		wantOffsets []int32
		wantRows    []int
		wantErr     error
	}{
		{
			name: "short last page", rows: 5, wantOffsets: []int32{0, 2, 4},
			wantRows: data[:5],
		},
		{
			name: "exact fill", rows: 6, wantOffsets: []int32{0, 2, 4, 6},
			wantRows: data[:6],
		},
		{
			name: "overflow", rows: 7, wantOffsets: []int32{0, 2, 4, 6},
			wantErr: behavior.ErrOffsetPageLimit,
		},
		{
			name: "known overflow", rows: 7, total: new(int64(7)), wantOffsets: []int32{0, 2, 4},
			wantErr: behavior.ErrOffsetPageLimit,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var offsets []int32
			got, err := behavior.ReadOffsetPages(2, 3, func(offset, limit int32) (behavior.OffsetPage[int], error) {
				offsets = append(offsets, offset)
				if limit != 2 || offset < 0 || offset > test.rows {
					t.Fatalf("unexpected request for offset %d with limit %d", offset, limit)
				}
				return behavior.OffsetPage[int]{Items: data[offset:min(offset+limit, test.rows)], Total: test.total}, nil
			})
			if !slices.Equal(offsets, test.wantOffsets) {
				t.Errorf("requested offsets %v, want %v", offsets, test.wantOffsets)
			}
			if !slices.Equal(got, test.wantRows) || !errors.Is(err, test.wantErr) {
				t.Errorf("read %v, %v, want %v, %v", got, err, test.wantRows, test.wantErr)
			}
		})
	}
}

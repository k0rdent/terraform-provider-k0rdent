package acceptance

import "testing"

func TestPipelineCapacityModes(t *testing.T) {
	t.Parallel()
	const pool = `{"pool":{"node_count":2}}`
	for _, tc := range []struct {
		name, pool, blocker string
		want                failedCreateMode
		err                 string
	}{
		{"default", "", "", failedCreateMode{blocker: true}, ""},
		{"disabled", "", "0", failedCreateMode{}, ""},
		{"explicit", "", "1", failedCreateMode{blocker: true}, ""},
		{"pool", pool, "", failedCreateMode{pool: pool}, ""},
		{"pool-with-blocker-disabled", pool, "0", failedCreateMode{pool: pool}, ""},
		{"mutually-exclusive", pool, "1", failedCreateMode{}, "not both"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseFailedCreateMode(tc.pool, tc.blocker)
			requireCapacityError(t, err, tc.err)
			if got != tc.want {
				t.Errorf("mode = %+v, want %+v", got, tc.want)
			}
		})
	}
}

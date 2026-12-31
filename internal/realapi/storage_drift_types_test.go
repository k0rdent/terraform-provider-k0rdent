package realapi

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestStorageDriftOnlyAcceptsTheSchemaEmptyValue(t *testing.T) {
	for _, tc := range []struct {
		before, after string
		settled       bool
	}{
		{"null", "{}", true},
		{"{}", "null", true},
		{"[]", "{}", false},
		{"null", "[]", false},
		{`""`, "{}", false},
	} {
		t.Run(tc.before+" to "+tc.after, func(t *testing.T) {
			var r plannedResource
			err := json.Unmarshal(fmt.Appendf(nil, `{"address":%q,"change":{"actions":["update"],"before":{"metadata":[{"annotations":%s}]},"after":{"metadata":[{"annotations":%s}]}}}`, claimAddress, tc.before, tc.after), &r)
			if err != nil {
				t.Fatal(err)
			}
			if got := settled(r); got != tc.settled {
				t.Errorf("settled = %t, want %t, differences %v", got, tc.settled, r.changedPaths())
			}
		})
	}
}

package main

import (
	"bytes"
	"math"
	"strings"
	"testing"
)

func TestWeightedCRUDEnforcesBothCeilings(t *testing.T) {
	t.Parallel()
	aboveTotal := math.Nextafter(weightedCRUDLimit, math.Inf(1))
	for name, test := range map[string]struct {
		managed int
		total   float64
		ratio   float64
		want    string
	}{
		"at both ceilings":                   {10, weightedCRUDLimit, crudPerTypeLimit, ""},
		"more CRUD and more resources":       {11, aboveTotal, aboveTotal / 11, "weighted CRUD total"},
		"fewer resources with the same CRUD": {9, weightedCRUDLimit, weightedCRUDLimit / 9, "weighted CRUD per resource"},
		"no resources":                       {0, weightedCRUDLimit, 0, "weighted CRUD requires at least one managed-resource documentation page"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			current := report{Managed: test.managed, WeightedCRUD: test.total, WeightedCRUDPerResource: test.ratio}
			err := checkCRUD(&out, current)
			if test.want == "" {
				if err != nil {
					t.Fatalf("at both ceilings: %v", err)
				}
				if got := out.String(); !strings.Contains(got, "10 managed resources") || !strings.Contains(got, "Current | Ceiling") {
					t.Fatalf("summary omits resource count or ceilings: %s", got)
				}
			} else if err == nil || !strings.HasPrefix(err.Error(), test.want) || strings.Contains(err.Error(), "\n") {
				t.Fatalf("wanted just %q, got %v", test.want, err)
			}
		})
	}
}

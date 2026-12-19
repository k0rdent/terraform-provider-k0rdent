package main

import (
	"fmt"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/tools/golines"
)

// Count physical source lines independently of declaration names and buckets.
// The product total includes the SDK and new helpers.
func productLines(name string, body []byte) int {
	product := strings.HasPrefix(name, "internal/provider/") || strings.HasPrefix(name, "internal/k0rdent/")
	if !product || strings.HasSuffix(name, "_test.go") {
		return 0
	}
	return golines.CountNonTest(name, body)
}

// Compare unchanged declarations at the original resource share. Product totals
// include unrelated changes, so they serve as context only.
func (r rewriteReport) savingsWarning() string {
	c := r.Candidate
	ceiling := min(weightedCRUDLimit, crudPerTypeLimit*float64(c.Managed))
	if c.Managed > 0 && c.WeightedCRUD <= ceiling && c.WeightedCRUD+r.RetainedWeight > ceiling {
		return fmt.Sprintf("unexplained CRUD savings: %.2f weighted lines plus %.2f reclassified lines exceed the %.2f ceiling", c.WeightedCRUD, r.RetainedWeight, ceiling)
	}
	return ""
}

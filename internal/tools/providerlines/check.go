package main

import (
	"errors"
	"fmt"
	"io"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

// The caps use the exact weighted census of the baseline commit 7509278b.
const (
	weightedCRUDLimit = 3690.5102252197557
	crudPerTypeLimit  = 369.0510225219756
)

func checkCRUD(stdout io.Writer, current report) error {
	if current.Managed <= 0 {
		return errors.New("weighted CRUD requires at least one managed-resource documentation page")
	}
	w := cliout.New(stdout)
	w.Println("## Weighted CRUD")
	w.Println()
	w.Printf("Measured %d managed resources and %d raw CRUD lines.\n\n", current.Managed, current.RawCRUD)
	w.Println("| Measure | Current | Ceiling |")
	w.Println("| --- | ---: | ---: |")
	w.Printf("| Weighted CRUD lines | %.12f | %.12f |\n", current.WeightedCRUD, weightedCRUDLimit)
	w.Printf("| Weighted CRUD lines per resource | %.12f | %.12f |\n\n", current.WeightedCRUDPerResource, crudPerTypeLimit)
	var violations []error
	if current.WeightedCRUD > weightedCRUDLimit {
		violations = append(violations, fmt.Errorf("weighted CRUD total %.17g exceeds %.17g", current.WeightedCRUD, weightedCRUDLimit))
	}
	if current.WeightedCRUDPerResource > crudPerTypeLimit {
		violations = append(violations, fmt.Errorf("weighted CRUD per resource %.17g exceeds %.17g", current.WeightedCRUDPerResource, crudPerTypeLimit))
	}
	return errors.Join(append(violations, w.Err())...)
}

package main

import (
	"errors"
	"strings"
	"testing"
)

func TestHardwareStorageReportsNotProvenWithoutShareTypes(t *testing.T) {
	d := hardwarePlatformDriver(t, 3, 0)
	row, err := runHardwareStep(t.Context(), d, releaseStep{hardwareTerraform, stepStorage})
	t.Logf("storage row %+v, error %v", row, err)
	if !errors.Is(err, errHardwareStorageUnavailable) || !qualifiesForHardwareWait(row) ||
		!strings.Contains(row.Reason, "storage not proven") || !strings.Contains(row.Reason, "zero share types") {
		t.Fatalf("want an explicit storage proof gap, got %+v, %v", row, err)
	}
}

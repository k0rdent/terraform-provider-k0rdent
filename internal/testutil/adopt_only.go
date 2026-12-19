package testutil

import (
	_ "embed"
	"fmt"
	"strconv"
	"strings"
)

//go:embed testdata/adopt-only.tf
var adoptOnlyModule string

// AdoptOnlyModule returns the exact module published in the import guide.
func AdoptOnlyModule() string {
	return adoptOnlyModule
}

// AdoptOnlyConfig adapts the guide module to a test's platform inputs.
func AdoptOnlyConfig(clusterType, clusterTypeRef, workerPool string) string {
	return "\n" + strings.NewReplacer(
		"k0rdent_kubernetes_cluster", clusterType,
		`"/v1/regions/us-texas-1/compute/cluster-types/gpu-training"`, strconv.Quote(clusterTypeRef),
		`"gpu-workers"`, strconv.Quote(workerPool),
	).Replace(adoptOnlyModule)
}

// AdoptOnlyMovedBlock moves a single cluster into the keyed adopt-only module.
func AdoptOnlyMovedBlock(clusterType, name string) string {
	return fmt.Sprintf(`
moved {
  from = %[1]s.test
  to   = %[1]s.test[%[2]q]
}
`, clusterType, name)
}

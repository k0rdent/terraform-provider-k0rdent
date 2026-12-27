package acceptance

import (
	"testing"
)

// A new create token on a failed cluster waits for the cluster like any other
// apply. It gives the platform's reason if the cluster stays failed, and
// writes the token if it comes back.
func requireInferenceVersion(t *testing.T, name string, want int) {
	t.Helper()
	var row struct{ ClusterType string }
	readFakeJSON(t, clusterAPIPath(name), &row)
	if row.ClusterType != inferenceVersion(want) {
		t.Errorf("the cluster is on %s, want version %d", row.ClusterType, want)
	}
}

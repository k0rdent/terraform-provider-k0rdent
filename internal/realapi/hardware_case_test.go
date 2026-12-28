package realapi

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
)

// TestACreateTellsTheRunnerWhoseClusterItIs checks that the runner can
// associate a cluster with its test using the UID from the create response.
func TestACreateTellsTheRunnerWhoseClusterItIs(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(hardwareturn.DirEnv, dir)
	names := newSweepTestList(t, sweepTestEndpoint)
	for _, collection := range []string{"/compute/clusters", "/compute/instance-groups"} {
		resp := createTestResponse(http.MethodPost, sweepTestScope+collection, http.StatusAccepted, strings.NewReader(sweepCreateBody))
		if err := RecordCreate(sweepTestList(names, sweepTestEndpoint), resp); err != nil {
			t.Fatal(err)
		}
	}
	made, err := (&hardwareturn.Desk{Dir: dir}).Made()
	if err != nil || !slices.Equal(made, []string{strings.ToLower(sweepTestUID)}) {
		t.Errorf("the runner reads %v, %v, want the cluster alone", made, err)
	}
}

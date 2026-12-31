//go:build unix

package acceptance

import (
	"net/http"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
)

func TestDestroyRetryRejectsWritesFromAnEmptyPlan(t *testing.T) {
	t.Parallel()
	const uid = "held-uid"
	const path = goneFixturePath
	trace := destroyTrace{
		rows: []pipelineRequest{
			{method: http.MethodGet, path: path, status: http.StatusNotFound},
			{method: http.MethodDelete, path: path, status: http.StatusNoContent},
			{method: http.MethodGet, path: path, status: http.StatusNotFound},
		},
		answers: []clusterAnswer{{row: 0, path: path, gone: true}, {row: 2, path: path, gone: true}},
	}
	if err := checkDestroyRetry(&tfjson.Plan{}, clusterType+".test", uid, path, trace, 1); err == nil ||
		!strings.Contains(err.Error(), "the empty destroy plan sent") {
		t.Fatalf("the destroy retry returned %v for a DELETE from an empty plan", err)
	}
}

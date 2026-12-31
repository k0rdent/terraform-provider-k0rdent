package acceptance

import (
	"net/http"
	"testing"
)

func TestPipelineReadDoesNotTreatGateway404AsGone(t *testing.T) {
	t.Parallel()
	p := pipelineCleanupFixture(t,
		pipelineCleanupStep{method: http.MethodGet, status: http.StatusNotFound, body: "404 page not found"},
		pipelineCleanupStep{method: http.MethodGet, status: http.StatusOK, state: "active"},
	)
	if row := p.read(t.Context()); row == nil || row.UID != "fixture" {
		t.Fatalf("after a gateway 404, read = %+v, want the live cluster", row)
	}
}

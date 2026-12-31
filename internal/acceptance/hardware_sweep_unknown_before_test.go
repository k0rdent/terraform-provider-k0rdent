package acceptance

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func TestHardwareSweepReportsUIDAfterUnknownBefore(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	project := sweepTarget(t, "project")
	path, requests := finalSweepFixture(t, map[string][]finalSweepReply{
		project.list: {{http.StatusOK, fmt.Sprintf(`{"projects":[{"id":%q,"uid":%q,"organizationId":%q}]}`, sweptID, sweptUID, sweptOrg)}},
	})
	before := realapi.SweepObject{Kind: "project", ID: sweptID, Parent: sweptOrg}
	if err := realapi.RecordSweepBefore(sweepFixtureBinding(path), before); err != nil {
		t.Fatal(err)
	}
	checkSweepError(t, runSweepers(sweptRegion), "unexpected project", sweptID)
	for _, req := range requests() {
		if req.method == http.MethodDelete {
			t.Errorf("sweep deleted a project whose previous UID is unknown: %+v", req)
		}
	}
}

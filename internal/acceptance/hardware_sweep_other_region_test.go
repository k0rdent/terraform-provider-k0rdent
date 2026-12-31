package acceptance

import (
	"fmt"
	"net/http"
	"os"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func TestHardwareSweepReportsRecordedLeftoverOutsideDeleteRegions(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	const path = "/v1/regions/other/projects/second/storage/file-stores/acc-leftover"
	list, requests := finalSweepFixture(t, map[string][]finalSweepReply{
		path: {{http.StatusOK, fmt.Sprintf(`{"uid":%q,"state":"active"}`, sweptUID)}},
	})
	recordFinalSweepObjects(t, list, realapi.SweepObject{Kind: "file store", ID: "acc-leftover", Region: "other", Project: "second"})
	checkSweepError(t, runSweepers(sweptRegion), `file store "acc-leftover" in region "other", project "second"`, "still there")
	checkRecordedDeletes(t, requests(), sweptUID)
}

func TestHardwareSweepSmokeRecordsCreateUID(t *testing.T) {
	fakeOnly(t, "the smoke run uses the fake")
	if os.Getenv("TF_ACC") == "" {
		skipTest(t, "TF_ACC=1 starts the fake")
	}
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	path := startSweepList(t, endpoint)
	if !t.Run("fake smoke", TestAccCluster_AbsoluteClusterTypeCreates) {
		t.Fatal("the smoke case failed")
	}
	t.Cleanup(func() { checkSmokeReceipts(t, path) })
}

func checkSmokeReceipts(t *testing.T, path string) {
	t.Helper()
	list, err := realapi.ReadHardwareSweep(path, sweepFixtureRun, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	for _, object := range []realapi.SweepObject{
		{Kind: "cluster", ID: "acc-ctref-absolute-cluster", Region: accRegion, Project: accProject},
		{Kind: "instance group", ID: "acc-ctref-absolute-instance-group", Region: accRegion, Project: accProject},
	} {
		found := false
		for made := range list.Made {
			record := object
			record.UID = made.UID
			found = found || (record == made && realapi.ValidSweepUID(made.UID))
		}
		if !found {
			t.Errorf("no create UID for %+v in %v", object, list.Made)
		}
	}
}

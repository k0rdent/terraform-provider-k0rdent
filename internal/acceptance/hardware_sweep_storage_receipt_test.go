package acceptance

import (
	"os"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

// Check the storage create through the recorder used by the acceptance runs.
// Match the receipt to the live UID before Terraform destroys the file store.
func TestHardwareSweepRecordsFileStoreCreateUID(t *testing.T) {
	fakeOnly(t, "the file store receipt uses the fake")
	if os.Getenv("TF_ACC") == "" {
		skipTest(t, "TF_ACC=1 starts the fake")
	}
	const name = "acc-file-store-sweep-receipt"
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	receipts := startSweepList(t, endpoint)
	cli := newCLIRun(t)
	recorder := newPipelineRecorder(t, endpoint)
	cli.addEnv("K0RDENT_ENDPOINT", recorder.endpoint)
	cli.write(fileStoreConfig(name, "sweep receipt", 1024, "{}"))
	cli.destroyOnCleanup()
	cli.must("apply", "-auto-approve", "-input=false")
	uid := fakeUID(t, fileStorePath(map[string]string{"id": name, "region": accRegion, "project": accProject}))
	list, err := realapi.ReadHardwareSweep(receipts, sweepFixtureRun, endpoint)
	object := realapi.SweepObject{Kind: "file store", ID: name, Region: accRegion, Project: accProject, UID: uid}
	if err != nil || !realapi.ValidSweepUID(uid) || !list.Made[object] {
		t.Fatalf("the file store create recorded %v, want %v: %v", list.Made, object, err)
	}
}

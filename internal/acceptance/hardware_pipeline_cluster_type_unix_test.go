//go:build unix

package acceptance

import (
	"os"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func TestAccHardwarePipeline_ClusterTypeWithPrivateRecorder(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		skipTest(t, "set TF_ACC=1 to start the fake API")
	}
	fakeOnly(t, "the test runs the hardware recorder against the fake")
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	startSweepList(t, endpoint)
	t.Run("new cluster", func(t *testing.T) {
		p := newPipelineRun(t, "private")
		n := newCluster{sharedCluster: &sharedCluster{pipelineRun: p}}
		n.configure()
		p.plan("private-create", 0)
	})
	t.Run("shared cluster", func(t *testing.T) {
		runSharedCluster(t, sharedChecks()[:1])
	})
}

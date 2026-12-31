//go:build unix

package acceptance

import (
	"os"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func TestAccHardwareSmoke_WithPrivateRecorder(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		skipTest(t, "set TF_ACC=1 to start the fake API")
	}
	fakeOnly(t, "the test runs the hardware recorder against the fake")
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	startSweepList(t, endpoint)
	runAbsoluteClusterTypeCreates(t)
}

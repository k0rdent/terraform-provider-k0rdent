//go:build unix

package acceptance

import (
	"os"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestAccRetryVerdict_EveryCreateSettlesBetweenApplies(t *testing.T) {
	fakeOnly(t, "it controls when the create settles")
	if os.Getenv("TF_ACC") == "" {
		skipTest(t, "TF_ACC is not set, so there is no fake to run against")
	}
	t.Parallel()
	const child = "PIPELINE_RETRY_ALWAYS_SETTLES"
	if os.Getenv(child) == "1" {
		runPipelineCreatingRetries(t, false, func(p *pipelineRun, hold *creatingHold, beforeApply bool) {
			if !beforeApply {
				hold.released.Store(true)
				p.wait("active")
			}
		})
		return
	}
	out := runBrokenChild(t, t.Name(), []string{child + "=1", testmatrix.OtherCLIsEnv + "="})
	mustSay(t, "retry verdict", out,
		"none of the 3 creates shows an apply that waited, because each settled between two applies or within one poll interval.",
		"this alone isn't a provider fault.")
}

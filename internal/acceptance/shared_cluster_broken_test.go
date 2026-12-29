package acceptance

import (
	"os"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

const sharedFailure = "SHARED_CLUSTER_FAIL"

// TestAccSharedCluster_AFailedCheckHidesNoOther removes the cluster's tags and
// state entry in the failing check. Later checks must work without either.
func TestAccSharedCluster_AFailedCheckHidesNoOther(t *testing.T) {
	fakeOnly(t, "it breaks a check on purpose")
	if os.Getenv("TF_ACC") == "" {
		skipTest(t, "TF_ACC is not set, so there is no fake to run against")
	}
	if failed := os.Getenv(sharedFailure); failed != "" {
		runBrokenSharedCheck(t, failed)
		return
	}
	t.Parallel()
	for _, failed := range []string{testmatrix.SharedAbsoluteType, testmatrix.SharedMove, testmatrix.SharedOlderCluster, testmatrix.SharedRecovery,
		testmatrix.SharedTags, testmatrix.SharedRename, testmatrix.SharedWrongToken, testmatrix.SharedRefusedVersion,
		testmatrix.SharedTakenID} {
		t.Run(failed, func(t *testing.T) {
			t.Parallel()
			checkSharedFailure(t, failed)
		})
	}
}

func runBrokenSharedCheck(t *testing.T, failed string) {
	t.Helper()
	checks := sharedChecks()
	for i, check := range checks {
		if check.name == failed {
			checks[i].run = func(s *sharedCluster) {
				check.run(s)
				if check.state {
					s.held.expect(0, "state", "rm", s.address())
				}
				s.setTags(map[string]string{})
				s.t.Fatal("failed on purpose")
			}
		}
	}
	runSharedCluster(t, checks)
}

func checkSharedFailure(t *testing.T, failed string) {
	t.Helper()
	out := runSharedFailure(t, failed)
	for _, check := range sharedChecks() {
		verdict := "--- PASS: "
		if check.name == failed {
			verdict = "--- FAIL: "
		}
		if line := verdict + "TestAccSharedCluster_AFailedCheckHidesNoOther/" + check.name + " ("; !strings.Contains(out, line) {
			t.Errorf("the output has no %q", line)
		}
	}
	if !strings.Contains(out, "--- FAIL: TestAccSharedCluster_AFailedCheckHidesNoOther (") {
		t.Error("the test passed with a failed check")
	}
	if t.Failed() {
		t.Log(out)
	}
}

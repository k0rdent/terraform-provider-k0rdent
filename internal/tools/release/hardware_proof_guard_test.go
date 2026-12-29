package main

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestAResumeRefusesAnotherAPIVersion(t *testing.T) {
	for _, tc := range []struct {
		was, now string
		refused  bool
	}{{"v1.3.2", "v1.3.2", false}, {"v1.3.2", "v1.3.3", true}, {"", "v1.3.2", true}} {
		d := hardwareReleaseDriver{do: env{}, directory: t.TempDir()}
		d.progress = hardwareProgress{Receipt: releaseReceipt{Version: sourceReceiptVersion, Environment: proofHardware,
			Tree: proofCommitFixture, APIVersion: tc.was}}
		if err := writeHardwareJSON(filepath.Join(d.directory, hardwareProgressFile), d.progress); err != nil {
			t.Fatal(err)
		}
		d.progress.Receipt.APIVersion = tc.now
		err := d.loadProgress()
		if refused := err != nil; refused != tc.refused || refused && !strings.Contains(err.Error(), "ran API") {
			t.Errorf("a resume from %q on %q returned %v", tc.was, tc.now, err)
		}
	}
}

func TestTheRunNeedsTheAPIVersionOfItsTree(t *testing.T) {
	t.Chdir("../../..")
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	pinned := strings.TrimSpace(string(readFile(t, "ci/real-api/api-version")))
	var d hardwareReleaseDriver
	t.Setenv("REAL_API_VERSION", pinned)
	if err := d.readAPIVersion(t.Context()); err != nil || d.progress.Receipt.APIVersion != pinned {
		t.Fatalf("recorded %q: %v", d.progress.Receipt.APIVersion, err)
	}
	t.Setenv("REAL_API_VERSION", pinned+"9")
	if err := d.checkAPIVersion(t.Context()); err == nil || !strings.Contains(err.Error(), "during the run") {
		t.Errorf("an upgrade during the run returned %v", err)
	}
	if err := d.readAPIVersion(t.Context()); err == nil || !strings.Contains(err.Error(), "this tree is for") {
		t.Errorf("another API version returned %v", err)
	}
}

// The release notes name what an override leaves unproven, and that's never one
// of the requested checks.
func TestAnOverrideNamesEveryCheckItWaives(t *testing.T) {
	t.Parallel()
	clis, err := parseReleaseCLIs(proofWorkflowFixture)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range hardwareReleaseSteps(clis) {
		waived := waivedChecks(step, clis)
		for _, requested := range testmatrix.RequestedTests() {
			for _, check := range waived {
				if (check == requested || strings.HasPrefix(check, requested+"/")) && !holdsRequestedTest(step.Step) {
					t.Errorf("an override of %s covers %s", step.Step, check)
				}
			}
		}
		want := map[string]int{
			stepPipelineShared: len(testmatrix.NewClusterChecks(nil)) + len(clis) - 1,
			stepEarlyDeletes:   len(testmatrix.EarlyDeleteChecks(nil)) + len(clis) - 1,
		}[step.Step]
		if want == 0 {
			continue
		}
		approval := hardwareOverride{Release: "v0.2.0", Steps: []hardwareOverrideStep{{releaseStep: step, Reason: "Lab outage.", Checks: waived}}}
		if len(waived) != want {
			t.Errorf("an override of %s waives %d checks, want %d", step.Step, len(waived), want)
		}
		for _, check := range waived {
			if !strings.Contains(approval.releaseNotes(), "not checked: "+check+"\n") {
				t.Errorf("the release notes leave out %s", check)
			}
		}
	}
}

// One reading right after a delete can still count the deleted cluster.
func TestRestIsPlannedWhileADeletedClusterStillCounts(t *testing.T) {
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	t.Setenv("REAL_API_VERSION", "v1.3.2")
	for _, early := range []int{3, 2, 1} {
		var reads atomic.Int32
		full, room := hardwareQuotaViewHTTP(t, projectQuotaView(3, early)), hardwareQuotaHTTP(t, "3")
		d := hardwarePlatformDriverWithCatalogs(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && reads.Add(1) == 1 {
				full.ServeHTTP(w, r)
				return
			}
			room.ServeHTTP(w, r)
		}), 0, platformEmptyShareTypePage)
		cases, err := d.cases(context.Background(), fixtureStep(stepRest))
		if err != nil || len(cases) != 1 || cases[0].nodes != 3 {
			t.Errorf("with %d nodes used in the first reading, rest is planned as %+v: %v", early, cases, err)
		}
	}
}

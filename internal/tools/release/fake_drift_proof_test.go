package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

// restJudgeRunner substitutes capacity and admission while running the real rest
// command and carrying its result through the pool.
type restJudgeRunner struct {
	landscape
	driver *hardwareReleaseDriver
}

func (r *restJudgeRunner) cases(_ context.Context, step releaseStep) ([]hardwareCase, error) {
	job := *r.driver
	return []hardwareCase{{name: step.Step, run: func(ctx context.Context) (string, error) {
		err := job.runStep(ctx, step)
		return job.caseNote, err
	}}}, nil
}

func recordRestForJudge(t *testing.T, d *hardwareReleaseDriver, setup string) {
	t.Helper()
	evidenceMake(t, d, "#!/bin/sh\n[ \"$2\" = real-api-check-hardware ] || exit 1\n"+setup+"cat <<'END'\n"+
		strings.Replace(restPassLog, comparisonLine, "FAIL fake drift /run/compare.txt\n", 1)+"END\n")
	runner := &restJudgeRunner{driver: d}
	row, err := runHardwareStep(t.Context(), runner, fixtureStep(stepRest))
	if err != nil || row.Status != proofPassed || row.FakeDrift != proofFailed {
		t.Fatalf("rest: %+v, %v", row, err)
	}
	if err := d.record(row, nil); err != nil {
		t.Fatal(err)
	}
	// Starting rest invalidates the previous sweep, which runs again.
	if err := d.record(releaseProofRow{releaseStep: fixtureStep(stepSweep), Status: proofPassed}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestJudgingRefusesAnotherHardwareRunsPass(t *testing.T) {
	d, s := judgedDriver(t, "", func(rest *releaseProofRow) { rest.FakeDrift = proofFailed })
	recordRestForJudge(t, d, "echo '   run rapi-hw-1, results in /run/rapi-hw-1/results.txt'\n")
	s.write(t, hardwareRecordFixture, `{"runs":[{"id":"rapi-hw-1","fake_drift":"FAIL"},{"id":"rapi-hw-2","fake_drift":"PASS"}]}`)
	assertJudgeRefuses(t, d, s, "rapi-hw-2", "rapi-hw-1")
}

func TestJudgingRefusesAProofWithoutARecordedRun(t *testing.T) {
	d, s := judgedDriver(t, "", func(rest *releaseProofRow) { rest.FakeDrift = proofFailed })
	s.write(t, hardwareRecordFixture, `{"runs":[{"id":"rapi-hw-1","fake_drift":"PASS"}]}`)
	assertJudgeRefuses(t, d, s, "rapi-hw-1", "no recorded hardware run ID")
}

func TestJudgingUsesTheLatestRestAttempt(t *testing.T) {
	for _, tc := range []struct{ name, setup, message string }{
		{"identifies the new run", "echo '   run rapi-hw-2, results in /run/rapi-hw-2/results.txt'\n", "set RUN_ID=rapi-hw-2"},
		{"the new run has no ID", "", "no recorded hardware run ID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, s := judgedDriver(t, "", func(rest *releaseProofRow) { rest.FakeDrift = proofFailed })
			recordRestForJudge(t, d, "echo '   run rapi-hw-1, results in /run/rapi-hw-1/results.txt'\n")
			if err := d.restoreProgress(stepRest); err != nil {
				t.Fatal(err)
			}
			recordRestForJudge(t, d, tc.setup)
			s.write(t, hardwareRecordFixture, `{"runs":[{"id":"rapi-hw-1","fake_drift":"PASS"},{"id":"rapi-hw-2","fake_drift":"PASS"}]}`)
			assertJudgeRefuses(t, d, s, "rapi-hw-1", tc.message)
			if tc.setup != "" {
				assertJudgeWritesReceipt(t, d, s, "rapi-hw-2")
			}
		})
	}
}

func TestJudgingUsesTheIDFromTheHardwareCommand(t *testing.T) {
	d, s := judgedDriver(t, "", func(rest *releaseProofRow) { rest.FakeDrift = proofFailed })
	s.write(t, ".git/info/exclude", "/.real-api/\n")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	tf := filepath.Join(s.proof, "test-terraform")
	if err = os.WriteFile(tf, []byte("#!/bin/sh\necho 'Terraform v1.17.2'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	d.do["REST_HARDWARE_SETUP_TEST_BINARY"] = binary
	d.do["TF_BIN"] = tf
	d.do["REAL_API_VERSION"] = d.progress.Receipt.APIVersion
	d.do["REAL_API_CLUSTER_TYPE"] = "type"
	d.do["K0RDENT_CLIENT_ID"] = "fixture"
	d.do["K0RDENT_CLIENT_SECRET"] = "fixture"
	recordRestForJudge(t, d, "REAL_API_KUBE_CONTEXT= REAL_API_HEARTBEAT=invalid "+
		"\"$REST_HARDWARE_SETUP_TEST_BINARY\" -test.run='^TestRestHardwareSetupHelper$' || exit $?\n")
	dirs, err := os.ReadDir(filepath.Join(s.dir, ".real-api", "hardware"))
	if err != nil || len(dirs) != 2 || dirs[0].Name() != "h.lock" || !dirs[0].Type().IsRegular() || !dirs[1].IsDir() {
		t.Fatalf("want the lock file and one hardware run directory, got %v, %v", dirs, err)
	}
	id := dirs[1].Name()
	s.write(t, hardwareRecordFixture, fmt.Sprintf(`{"runs":[{"id":%q,"fake_drift":"PASS"}]}`, id))
	assertJudgeWritesReceipt(t, d, s, id)
}

func TestRestHardwareSetupHelper(t *testing.T) {
	if os.Getenv("REST_HARDWARE_SETUP_TEST_BINARY") == "" {
		t.Skip("subprocess for the hardware command's setup")
	}
	var failure bytes.Buffer
	// Setup names the run before checking the heartbeat. Stop there, before
	// preflight or any landscape work.
	if code := realapi.Main([]string{"hardware"}, os.Stdout, &failure); code != 1 || !strings.Contains(failure.String(), "REAL_API_HEARTBEAT") {
		t.Fatalf("hardware setup exited %d: %s", code, &failure)
	}
}

func assertJudgeWritesReceipt(t *testing.T, d *hardwareReleaseDriver, s releaseSequence, id string) {
	t.Helper()
	d.do["RUN_ID"] = id
	evidenceMake(t, d, "#!/bin/sh\n[ \"$2\" = real-api-fake-drift ] && [ \"$4\" = \"RUN_ID=$RUN_ID\" ]\n")
	if err := d.judgeFakeDrift(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.proof, hardwareProofFile)); err != nil {
		t.Errorf("no receipt: %v", err)
	}
}

func assertJudgeRefuses(t *testing.T, d *hardwareReleaseDriver, s releaseSequence, id, message string) {
	t.Helper()
	d.do["RUN_ID"] = id
	progress := filepath.Join(s.proof, hardwareProgressFile)
	before := readFile(t, progress)
	evidenceMake(t, d, "#!/bin/sh\necho started >\"$RELEASE_PROOF_DIR/started\"\n")
	if err := d.judgeFakeDrift(t.Context()); err == nil || !strings.Contains(err.Error(), message) {
		t.Errorf("want refusal containing %q, got %v", message, err)
	}
	for _, name := range []string{"started", hardwareProofFile} {
		if _, err := os.Stat(filepath.Join(s.proof, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("refusal left %s: %v", name, err)
		}
	}
	if !bytes.Equal(before, readFile(t, progress)) {
		t.Error("refusal changed progress")
	}
}

func TestReleaseJudgeRequiresTheSelectedRunsRecordedPass(t *testing.T) {
	for _, tc := range []struct {
		name, record, message string
	}{
		{name: "no record", message: "restore ci/real-api/hardware-record.json"},
		{name: "another run passed", record: `{"runs":[{"id":"rapi-hw-1","fake_drift":"PASS"}]}`, message: "rapi-hw-2 is missing"},
		{name: "empty verdict", record: `{"runs":[{"id":"rapi-hw-2"}]}`, message: "rapi-hw-2 has no comparison verdict"},
		{name: "failed verdict", record: `{"runs":[{"id":"rapi-hw-2","fake_drift":"FAIL"}]}`, message: "rapi-hw-2 has no passing comparison"},
		{name: "selected run passed", record: `{"runs":[{"id":"rapi-hw-2","fake_drift":"PASS"},{"id":"rapi-hw-1","fake_drift":"FAIL"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, s := judgedDriver(t, "rapi-hw-2", func(rest *releaseProofRow) { rest.FakeDrift = proofFailed })
			d.do["RUN_ID"] = "rapi-hw-2"
			if tc.record != "" {
				s.write(t, hardwareRecordFixture, tc.record)
			}
			evidenceMake(t, d, "#!/bin/sh\nprintf '%s\\n' \"$@\" >\"$RELEASE_PROOF_DIR/args\"\n")
			err := d.judgeFakeDrift(t.Context())
			if tc.message == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Errorf("want %q, got %v", tc.message, err)
			}
			_, statErr := os.Stat(filepath.Join(s.proof, hardwareProofFile))
			if tc.message == "" && statErr != nil || tc.message != "" && !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("unexpected receipt status: %v", statErr)
			}
			args := string(readFile(t, filepath.Join(s.proof, "args")))
			if !strings.Contains(args, "\nRUN_ID=rapi-hw-2\n") {
				t.Errorf("Make did not receive the selected run: %q", args)
			}
		})
	}
}

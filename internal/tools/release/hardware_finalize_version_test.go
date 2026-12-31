package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRejudgingHardwareCannotPublishAcrossAnAPIVersionChange(t *testing.T) {
	d, s := judgedDriver(t, "rapi-hw-42", func(rest *releaseProofRow) { rest.FakeDrift = proofFailed })
	t.Setenv("REAL_API_VERSION", "v1.3.4")
	d.do["RUN_ID"] = "rapi-hw-42"
	s.write(t, hardwareRecordFixture, `{"runs":[{"id":"rapi-hw-42","fake_drift":"PASS"}]}`)
	evidenceMake(t, d, "#!/bin/sh\nexit 0\n")
	assertHardwareVersionRefusal(t, d, d.judgeFakeDrift(t.Context()))
}

func TestHardwareOverrideCannotPublishAcrossAnAPIVersionChange(t *testing.T) {
	d, s := judgedDriver(t, "", func(rest *releaseProofRow) { rest.Status = proofFailed })
	t.Setenv("REAL_API_VERSION", "v1.3.4")
	// The override waives a step without a pass and leaves all other gates in place.
	for _, step := range d.steps {
		if step.Step == stepRest {
			approval := filepath.Join(s.proof, "approval.json")
			d.do[hardwareOverrideFile] = approval
			body := fmt.Sprintf(`{"release":"v0.2.0","steps":[{"cli":%q,"step":"rest","reason":"The lab closed."}]}`, step.CLI)
			if err := os.WriteFile(approval, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	s.write(t, hardwareRecordFixture, "{}")
	assertHardwareVersionRefusal(t, d, d.finalizeOverride(t.Context()))
}

func assertHardwareVersionRefusal(t *testing.T, d *hardwareReleaseDriver, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "went from API v1.3.3 to v1.3.4") {
		t.Errorf("expected API version refusal, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(d.directory, hardwareProofFile)); !os.IsNotExist(err) {
		t.Errorf("a changed landscape got a receipt: %v", err)
	}
}

package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestExtrasCannotPublishAcrossAnAPIVersionChange(t *testing.T) {
	f := newSetsFixture(t)
	f.base.progress.Receipt.APIVersion = "v1.3.3"
	t.Setenv("REAL_API_VERSION", "")
	t.Setenv("REAL_API_KUBE_CONTEXT", "fixture")
	version := filepath.Join(f.base.directory, "api-version")
	t.Setenv("FIXTURE_API_VERSION", version)
	f.base.do["FIXTURE_API_VERSION"] = version
	setVersion := func(value string) {
		t.Helper()
		if err := os.WriteFile(version, []byte(value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	setVersion("v1.3.3")
	kubectl := "#!/bin/sh\nprintf 'registry.example/k0r-api:'\ncat \"$FIXTURE_API_VERSION\"\n"
	if err := os.WriteFile(filepath.Join(f.base.directory, "kubectl"), []byte(kubectl), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := f.start(false); err != nil {
		t.Fatal(err)
	}
	step := fixtureExtraSteps(t)[0]
	f.fail(step)
	if err := f.start(true); err == nil {
		t.Fatal("extra failure passed")
	}
	previous := f.receipt().Extra
	f.calls()
	delete(f.base.do, "FAIL_RUN")
	makePath := filepath.Join(f.base.directory, "make")
	originalMake := readFile(t, makePath)
	makeStub := strings.Replace(string(originalMake), "#!/bin/sh\n",
		"#!/bin/sh\ncase \"$*\" in *\"$FAIL_CLI\"*) printf 'v1.3.4\\n' > \"$FIXTURE_API_VERSION\";; esac\n", 1)
	if err := os.WriteFile(makePath, []byte(makeStub), 0o700); err != nil {
		t.Fatal(err)
	}
	assertHardwareVersionRefusal(t, f.base, f.start(true))
	pending, err := decodeReleaseReceipt(readFile(t, filepath.Join(f.base.directory, pendingExtras)))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(pending.Extra, previous) {
		t.Error("pending extras changed across the API version change")
	}
	setVersion("v1.3.3")
	if err := os.WriteFile(makePath, originalMake, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := f.start(true); err != nil {
		t.Fatal(err)
	}
	for _, row := range f.receipt().Extra {
		if row.releaseStep == step && row.Status == proofPassed && row.Failures == 1 {
			return
		}
	}
	t.Fatal("the resumed proof lost the earlier failure")
}

func TestExtraFailureStillNeedsANoteWhenAPIVersionReadFails(t *testing.T) {
	f := newSetsFixture(t)
	f.base.progress.Receipt.APIVersion = "v1.4.0-dev.10"
	if err := f.start(false); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_API_VERSION", "")
	t.Setenv("REAL_API_KUBE_CONTEXT", "fixture")
	marker := filepath.Join(f.base.directory, "kubectl-unavailable")
	t.Setenv("FIXTURE_KUBECTL_UNAVAILABLE", marker)
	f.base.do["FIXTURE_KUBECTL_UNAVAILABLE"] = marker
	kubectl := "#!/bin/sh\n[ ! -f \"$FIXTURE_KUBECTL_UNAVAILABLE\" ] || exit 1\nprintf 'registry.example/k0r-api:v1.4.0-dev.10\\n'\n"
	if err := os.WriteFile(filepath.Join(f.base.directory, "kubectl"), []byte(kubectl), 0o700); err != nil {
		t.Fatal(err)
	}
	makePath := filepath.Join(f.base.directory, "make")
	originalMake := readFile(t, makePath)
	makeStub := strings.Replace(string(originalMake), "#!/bin/sh\n",
		"#!/bin/sh\ncase \" $* \" in *\" "+stepSweep+" \"*) touch \"$FIXTURE_KUBECTL_UNAVAILABLE\";; esac\n", 1)
	if err := os.WriteFile(makePath, []byte(makeStub), 0o700); err != nil {
		t.Fatal(err)
	}
	extra := fixtureExtraSteps(t)
	failed := extra[0]
	f.fail(failed)
	if err := f.start(true); err == nil || !strings.Contains(err.Error(), "could not read the API's deployments") {
		t.Fatalf("expected the version read to fail after the sweep, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.base.directory, hardwareProofFile)); !os.IsNotExist(err) {
		t.Fatalf("the receipt was published without confirming the API version: %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(makePath, originalMake, 0o700); err != nil {
		t.Fatal(err)
	}
	delete(f.base.do, "FAIL_RUN")
	if err := f.start(true); err != nil {
		t.Fatal(err)
	}
	rows := f.receipt().Extra
	i := slices.IndexFunc(rows, func(row extraProofRow) bool { return row.releaseStep == failed })
	if i < 0 || rows[i].Status != proofPassed || rows[i].Failures != 1 {
		t.Errorf("the passing retry lost the failure for %s", stageName(failed))
	}
	if err := verifyExtraRows(rows, extra, ""); err == nil || !strings.Contains(err.Error(), extraFailureNotes) {
		t.Errorf("the receipt's note requirement returned %v", err)
	}
}

func TestExtraResumeWithFromDoesNotPublishOldProof(t *testing.T) {
	f := newSetsFixture(t)
	if err := f.start(false); err != nil {
		t.Fatal(err)
	}
	f.fail(releaseStep{hardwareTerraform, stepSweep})
	if err := f.start(true); err == nil {
		t.Fatal("the extra run passed with a failed sweep")
	}
	f.calls()
	pending := filepath.Join(f.base.directory, pendingExtras)
	old := readFile(t, pending)
	delete(f.base.do, "FAIL_RUN")
	f.base.do["FROM"] = stepRest

	err := f.start(true)
	if _, statErr := os.Stat(filepath.Join(f.base.directory, hardwareProofFile)); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("EXTRA_CLI_TESTS=1 FROM=rest made the old hardware proof public: %v", statErr)
	}
	if calls := f.calls(); err == nil || !strings.Contains(err.Error(), "EXTRA_CLI_TESTS=1 FROM=") || len(calls) != 0 {
		t.Fatalf("EXTRA_CLI_TESTS=1 FROM=rest returned %v and ran %v", err, calls)
	}
	if !bytes.Equal(old, readFile(t, pending)) {
		t.Error("the refused resume changed the pending proof")
	}

	delete(f.base.do, "FROM")
	if err := f.start(true); err != nil {
		t.Fatal(err)
	}
	if calls := f.calls(); len(calls) != 1 || calls[0].Step != stepSweep {
		t.Errorf("resuming the extra sweep ran %v", calls)
	}
	f.receipt()
}

func TestRequiredResumeCannotDiscardPendingExtraFailures(t *testing.T) {
	f := newSetsFixture(t)
	if err := f.start(false); err != nil {
		t.Fatal(err)
	}
	failed := fixtureExtraSteps(t)[0]
	f.fail(failed)
	if err := f.start(true); err == nil {
		t.Fatal("extra failure passed")
	}
	proof := filepath.Join(f.base.directory, hardwareProofFile)
	pending := filepath.Join(f.base.directory, pendingExtras)
	if err := os.Rename(proof, pending); err != nil {
		t.Fatal(err)
	}
	f.calls()
	delete(f.base.do, "FAIL_RUN")
	f.base.do["FROM"] = stepRest
	err := f.start(false)
	if err == nil || !strings.Contains(err.Error(), "EXTRA_CLI_TESTS=1") {
		t.Errorf("required resume left out an extra failure: %v, calls %v", err, f.calls())
	}
	if _, err := os.Stat(proof); !os.IsNotExist(err) {
		t.Errorf("receipt was published while extra failures were pending: %v", err)
	}
	delete(f.base.do, "FROM")
	if err := f.start(true); err != nil {
		t.Fatalf("could not resume the pending extras: %v", err)
	}
	receipt := f.receipt()
	for _, row := range receipt.Extra {
		if row.releaseStep == failed && row.Status == proofPassed && row.Failures == 1 && row.needsNote() {
			return
		}
	}
	t.Errorf("resumed extra set lost the earlier failure for %v: %+v", failed, receipt.Extra)
}

func TestExtraResumeUsesPendingResultsWhenAnOldReceiptIsPresent(t *testing.T) {
	f := newSetsFixture(t)
	if err := f.start(false); err != nil {
		t.Fatal(err)
	}
	proof := filepath.Join(f.base.directory, hardwareProofFile)
	old := readFile(t, proof)
	failed := fixtureExtraSteps(t)[0]
	f.fail(failed)
	if err := f.start(true); err == nil {
		t.Fatal("extra failure passed")
	}
	pending := filepath.Join(f.base.directory, pendingExtras)
	if err := os.Rename(proof, pending); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(proof, old, 0o600); err != nil {
		t.Fatal(err)
	}
	delete(f.base.do, "FAIL_RUN")
	if err := f.start(true); err != nil {
		t.Fatal(err)
	}
	for _, row := range f.receipt().Extra {
		if row.releaseStep == failed && row.needsNote() {
			return
		}
	}
	t.Errorf("the old receipt erased the pending failure for %v", failed)
}

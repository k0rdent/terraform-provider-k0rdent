package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func TestReleaseRepeatsAnUnreadyNewClusterAfterCleanup(t *testing.T) {
	for _, tc := range []struct {
		name, log string
		status    int
		retry     bool
	}{
		{"confirmed gone", "Error: The cluster is still being created", http.StatusNotFound, true},
		{"kept create", "Warning: The cluster is still being created\nError: Resource postcondition failed\nThe cluster isn't active.", http.StatusNotFound, true},
		{"uncertain read", "Error: The cluster did not become active\nAt the last read, the platform answered 503.", http.StatusNotFound, false},
		{"interrupted", "Error: The cluster is still being created\nInterrupt received", http.StatusNotFound, false},
		{"still there", "Error: The cluster is still being created", http.StatusOK, false},
		{"cleanup failed", "Error: The cluster is still being created\ncleanup didn't remove the cluster", http.StatusNotFound, false},
		{"later step failed", "Error: The cluster scale failed", http.StatusNotFound, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := unreadyCreateDriver(t, tc.log, tc.status)
			err := d.runMake(t.Context(), coreStep, []string{targetPipelineReal}, nil)
			if err == nil {
				t.Fatal("the first attempt passed")
			}
			s := &scriptedRun{results: map[releaseStep][]error{coreStep: {err, nil}}}
			r := hardwareRun{runner: s, report: io.Discard, journal: s.journal}
			err = r.schedule(t.Context(), []releaseStep{coreStep, sweepStep}, "")
			want := []releaseStep{coreStep, sweepStep}
			if tc.retry {
				want = []releaseStep{coreStep, coreStep, sweepStep}
			}
			if !slices.Equal(s.executed, want) || (err == nil) != tc.retry {
				t.Errorf("ran %v, want %v, error %v", s.executed, want, err)
			}
			if tc.retry && s.row(coreStep).Status != proofPassed {
				t.Errorf("retry left step at %s", s.row(coreStep).Status)
			}
		})
	}
}

func TestReleaseFullExampleNeedsItsCleanupBeforeRetry(t *testing.T) {
	for name, summary := range map[string]string{
		"cleaned": "nothing left on hardware from this run, in state or on the landscape",
		"unread":  "could not read hardware to check what's left there, outside state",
	} {
		t.Run(name, func(t *testing.T) {
			d := unreadyCreateDriver(t, hardwareturn.WalkthroughUnreadyCreate+"\n"+summary, http.StatusNotFound)
			err := d.runMake(t.Context(), fixtureStep(stepRest), []string{targetRestReal}, nil)
			if got, want := errors.Is(err, errUnreadyCreate), name == "cleaned"; got != want {
				t.Errorf("retry eligibility = %t, want %t, error %v", got, want, err)
			}
		})
	}
}

func unreadyCreateDriver(t *testing.T, log string, status int) *hardwareReleaseDriver {
	t.Helper()
	token := hardwareQuotaHTTP(t, "3")
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/regions/region-a/projects/project-a/compute/clusters/fixture" {
			token.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, `{"error":{"code":404,"message":"cluster is gone"}}`)
	}))
	t.Cleanup(api.Close)
	dir := t.TempDir()
	runner := "#!/bin/sh\nprintf '%s\\n' \"$UNREADY_CREATE_TEST_LOG\"\nexit 2\n"
	if err := os.WriteFile(filepath.Join(dir, "make"), []byte(runner), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	cfg := hardwarePreflightEnv(api.URL, api.URL)
	cfg["PATH"], cfg["UNREADY_CREATE_TEST_LOG"] = dir, log
	cfg[hardwareturn.DirEnv] = dir
	cfg[realapi.HardwareSweepNames], cfg[realapi.HardwareSweepRun] = filepath.Join(dir, "names"), "fixture"
	list := realapi.SweepList{Path: cfg[realapi.HardwareSweepNames], Run: "fixture", Endpoint: api.URL}
	uid := "45fac01c-551c-483f-8bad-158dfc955b31"
	if err := errors.Join(
		realapi.StartHardwareSweep(list.Path, list.Run, list.Endpoint),
		os.WriteFile(filepath.Join(dir, "clusters"), []byte(uid+"\n"), 0o600),
	); err != nil {
		t.Fatal(err)
	}
	if err := realapi.RecordSweepUID(list, realapi.SweepObject{Kind: "cluster", ID: "fixture", UID: uid, Region: "region-a", Project: "project-a"}); err != nil {
		t.Fatal(err)
	}
	return &hardwareReleaseDriver{do: cfg, directory: dir, report: io.Discard}
}

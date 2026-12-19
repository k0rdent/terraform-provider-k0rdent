package main

import (
	"slices"
	"testing"
)

func TestReleaseMakeArguments(t *testing.T) {
	t.Parallel()
	args := []string{"testacc-pipeline-real", "TF_BIN=/tools/terraform", "ACC_REAL_CONFIRM=[::1]:443",
		"ACC_REAL_PIPELINE_CREATE_TIMEOUT=2h30m", "ACC_REAL_PIPELINE_WAIT_SECONDS=100", "RUN=^TestAccPipeline_Volume\\z"}
	got, err := releaseMakeArgs(args)
	if err != nil || !slices.Equal(got, append([]string{"-j1"}, args...)) {
		t.Fatalf("releaseMakeArgs = %q, %v", got, err)
	}
	for _, bad := range [][]string{
		{"clean"}, {"sweep", "RUN=^TestAccExample\\z"}, {"sweep", "SWEEP_REGION=r;echo"},
		{"live-preflight", "TF_BIN=./terraform"}, {"testacc-real", "RUN=^'example"},
		{"test-kind-upgrade", "TESTACC_FLAGS=-count=1 -run=."}, {"sweep", "SWEEP_CONFIRM=bad host"},
	} {
		if _, err := releaseMakeArgs(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

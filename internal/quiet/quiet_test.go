package quiet

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestRunKeepsStdoutAndReportsWhetherTheCommandSucceeded(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, tc := range []struct {
		mode string
		ok   bool
	}{
		{"pass", true},
		{"fail", false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			env := append(os.Environ(), "QUIET_TEST_MODE="+tc.mode, "QUIET_TEST_DIR="+dir)
			out, ok := Run(env, dir, exec.Command(bin, "-test.run=^TestQuietProcess$", "--", "argument"))
			if out != tc.mode+" argument\n" || ok != tc.ok {
				t.Errorf("Run = (%q, %v), want (%q, %v)", out, ok, tc.mode+" argument\n", tc.ok)
			}
		})
	}
	if out, ok := Run(nil, "", exec.Command(filepath.Join(dir, "missing-command"))); out != "" || ok {
		t.Errorf("missing command returned (%q, %v), want empty stdout and false", out, ok)
	}
}

func TestQuietProcess(t *testing.T) {
	mode := os.Getenv("QUIET_TEST_MODE")
	if mode == "" {
		return
	}
	got, err := os.Stat(".")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.Stat(os.Getenv("QUIET_TEST_DIR"))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(got, want) {
		t.Fatal("command started in the wrong directory")
	}
	fmt.Fprintln(os.Stdout, mode, os.Args[len(os.Args)-1])
	fmt.Fprintln(os.Stderr, "keep stderr out of the returned text")
	if mode == "fail" {
		os.Exit(1)
	}
	os.Exit(0)
}

package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestRealAPICommandReportsHashVersionAndUsageOnSeparateStreams(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		arg    string
		stdout string
		stderr string
		exit   int
	}{
		{"hashing", "2\n", "", 0},
		{"unknown", "", "usage: realapi hash", 1},
	} {
		t.Run(tc.arg, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), bin, "-test.run=^TestRealAPIProcess$", "--", "hash", tc.arg)
			cmd.Env = append(os.Environ(), "REAL_API_TEST_EXEC=1")
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			status := 0
			if err := cmd.Run(); err != nil {
				var exit *exec.ExitError
				if !errors.As(err, &exit) {
					t.Fatal(err)
				}
				status = exit.ExitCode()
			}
			if status != tc.exit || stdout.String() != tc.stdout || !matchesStderr(stderr.String(), tc.stderr) {
				t.Errorf("exit %d, stdout %q, stderr %q, want exit %d, stdout %q, stderr matching %q",
					status, &stdout, &stderr, tc.exit, tc.stdout, tc.stderr)
			}
		})
	}
}

func matchesStderr(got, want string) bool {
	if want == "" {
		return got == ""
	}
	return strings.Contains(got, want)
}

func TestRealAPIProcess(t *testing.T) {
	if os.Getenv("REAL_API_TEST_EXEC") != "1" {
		return
	}
	delimiter := slices.Index(os.Args, "--")
	if delimiter < 0 {
		t.Fatal("missing subprocess argument delimiter")
	}
	os.Args = append(os.Args[:1], os.Args[delimiter+1:]...)
	main()
}

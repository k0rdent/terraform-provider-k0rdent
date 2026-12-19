package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestFakeCommandRequiresLoopbackAndACredentialsFile(t *testing.T) {
	const child = "TEST_FAKE_API_CHILD"
	if os.Getenv(child) == "1" {
		sep := slices.Index(os.Args, "--")
		if sep == -1 {
			t.Fatal("missing fake command arguments")
		}
		os.Args = append([]string{"fakeapi"}, os.Args[sep+1:]...)
		main()
		return
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ address, message string }{
		{"0.0.0.0:0", "is not a loopback address"},
		{"127.0.0.1:0", "-secrets-file is required"},
	} {
		t.Run(tc.address, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, self, "-test.run=^TestFakeCommandRequiresLoopbackAndACredentialsFile$", "--", "-addr", tc.address)
			cmd.Env = append(os.Environ(), child+"=1")
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(out), tc.message) {
				t.Fatalf("fake exited with %v, output = %q", err, out)
			}
		})
	}
}

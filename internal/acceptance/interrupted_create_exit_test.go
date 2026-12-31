package acceptance

import (
	"errors"
	"os/exec"
	"testing"
)

func TestInterruptedCreateResult(t *testing.T) {
	t.Parallel()
	const warning = "Warning: The cluster is still being created\n" +
		"│ The run was interrupted while the cluster was creating.\n│ State records it untainted.\n"
	const complete = "Apply complete! Resources: 1 added, 0 changed, 0 destroyed.\n"
	const halted = "Error: execution halted\n"
	for _, tc := range []struct {
		name, out string
		wait      error
		wantError bool
	}{
		{name: "completed after interrupt", out: warning + complete},
		{name: "halted after interrupt", out: warning + halted, wait: &exec.ExitError{}},
		{name: "completed without warning", out: complete, wantError: true},
		{name: "warning without completion", out: warning, wantError: true},
		{name: "failed without halt", out: warning + complete, wait: &exec.ExitError{}, wantError: true},
		{name: "wait failed", out: warning + complete, wait: errors.New("could not wait"), wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := checkInterruptedCreateResult(tc.wait, tc.out); (err != nil) != tc.wantError {
				t.Errorf("interrupted apply check returned %v, want error = %t", err, tc.wantError)
			}
		})
	}
}

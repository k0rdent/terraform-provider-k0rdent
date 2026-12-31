package realapi

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

func TestHardwareWalkthroughGetsTheRunsTimeLimit(t *testing.T) {
	t.Parallel()
	source, err := os.ReadFile("../../examples/walkthrough/full/main.tf")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ limit, want string }{{"5h", "5h"}, {"", "3h"}, {"90m", "3h"}} {
		dir := t.TempDir()
		path := filepath.Join(dir, "main.tf")
		if err := os.WriteFile(path, source, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := raiseTimeouts(dir, tc.limit); err != nil {
			t.Fatal(err)
		}
		raised, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		// The cluster sets no update timeout. A run's provider setting gives it the limit.
		for operation, times := range map[string]int{"create": 2, "update": 1, "delete": 2} {
			want := operation + ` = "` + tc.want + `"`
			if got := strings.Count(string(raised), want); got != times {
				t.Errorf("with a limit of %q, %s stands %d times, want %d", tc.limit, want, got, times)
			}
		}
	}
}

func TestHardwareCommandLimitsFollowState(t *testing.T) {
	t.Setenv(envVar("OPERATION_TIMEOUT"), "4h")
	t.Setenv(commandLimitVariable, "")
	const start = `{"version":4,"resources":[
{"mode":"managed","type":"k0rdent_security_group","name":"this","instances":[{}]},
{"mode":"managed","type":"k0rdent_kubernetes_cluster","name":"this","instances":[{"dependencies":["k0rdent_security_group.this"]}]},
{"mode":"managed","type":"k0rdent_vpc_security_groups","name":"this","instances":[{"dependencies":["k0rdent_kubernetes_cluster.this","k0rdent_security_group.this"]}]},
{"mode":"data","type":"k0rdent_vpc","name":"list","instances":[{"dependencies":["k0rdent_vpc_security_groups.this"]}]},
{"mode":"managed","type":"terraform_data","name":"check","instances":[{"dependencies":["k0rdent_vpc_security_groups.this"]}]}`
	const extra = `,{"mode":"managed","type":"k0rdent_vpc_peering","name":"this","instances":[{"dependencies":["k0rdent_vpc_security_groups.this","k0rdent_security_group.this"]}]},
{"module":"module.application[\"one\"]","mode":"managed","type":"custom_resource","name":"this","instances":[{"dependencies":["k0rdent_vpc_peering.this"]}]}`
	for _, tc := range []struct {
		name, state string
		chain       int
		limit       time.Duration
	}{
		{"example", start + `]}`, 3, 12*time.Hour + 30*time.Minute},
		{"longer", start + extra + `]}`, 5, 20*time.Hour + 30*time.Minute},
		{"unreadable", `{"version":4,"resources":[`, 4, 16*time.Hour + 30*time.Minute},
		{"invalid state", `{"version":4,"resources":[{}]}`, 4, 16*time.Hour + 30*time.Minute},
		{"missing", "", 4, 16*time.Hour + 30*time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.state != "" {
				write(t, filepath.Join(dir, "terraform.tfstate"), tc.state)
			}
			if got := deleteChain([]byte(tc.state)); got != tc.chain {
				t.Errorf("chain = %d, want %d", got, tc.chain)
			}
			t.Setenv(commandLimitVariable, "43200")
			r := tfRun{hardware: true}
			if got, err := r.stepLimit(tfDestroy, dir); err != nil || got.run != tc.limit {
				t.Errorf("destroy limit = %s, %v, want %s", got.run, err, tc.limit)
			}
			if got, err := r.stepLimit(tfApply, dir); err != nil || got.run != 12*time.Hour+30*time.Minute {
				t.Errorf("apply limit = %s, %v", got.run, err)
			}
		})
	}
}

func TestHardwareRefusesShortCommandLimitBeforeSetup(t *testing.T) {
	t.Setenv(commandLimitVariable, "1")
	t.Setenv(envVar("OPERATION_TIMEOUT"), "4h")
	repo := t.TempDir()
	hw := hwRun{o: newOutput(io.Discard, io.Discard)}
	_, err := hw.setup(repo, execpath.TerraformCLI{})
	if err == nil || !strings.Contains(err.Error(), "REAL_API_COMMAND_LIMIT") || !strings.Contains(err.Error(), "43200") || !strings.Contains(err.Error(), `"1"`) {
		t.Fatalf("short command limit returned %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, realAPIDir)); !os.IsNotExist(err) {
		t.Fatalf("hardware setup started: %v", err)
	}
}

func TestHardwarePollIntervalUsesTheTestSwitch(t *testing.T) {
	t.Setenv(envVar("POLL_INTERVAL"), "7s")
	for _, tc := range []struct{ loopback, want string }{{"", "10s"}, {"1", "7s"}} {
		t.Setenv("REAL_API_HARDWARE_TEST_LOOPBACK", tc.loopback)
		if got := pollInterval(); got != tc.want {
			t.Errorf("poll interval with loopback %q = %q, want %q", tc.loopback, got, tc.want)
		}
	}
}

package realapi

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"
)

func TestCallersTerraformSettingsStayOut(t *testing.T) {
	for _, name := range callerTerraform() {
		t.Setenv(name, "") // so only this test's settings count
	}
	settings := map[string]string{"TF_VAR_subnets": "{}", "TF_VAR_quota_checks": "false", "TF_VAR_probe_image": "sh", "TF_CLI_ARGS": "-lock=false",
		"TF_CLI_ARGS_plan": "-refresh=false", "TF_WORKSPACE": "other", "TF_REATTACH_PROVIDERS": "{}", "TF_DATA_DIR": "/data", "TF_LOG": "off",
		envVar("API_VERSION"): "v0", envVar("DELETE_NONEMPTY_PROJECTS"): "true", envVar("POLL_INTERVAL"): "7s"}
	for name, value := range settings {
		t.Setenv(name, value)
	}
	got := callerTerraform("TF_VAR_probe_image")
	for name := range settings {
		kept := name == "TF_VAR_probe_image" || name == "TF_LOG" || name == envVar("POLL_INTERVAL")
		if slices.Contains(got, name) == kept {
			t.Errorf("%s left out %t, want %t", name, !kept, kept)
		}
	}
}

// applyLog simulates an apply that covers every address required by the
// selected switches except one.
func applyLog(build map[string]bool, without string) string {
	var log strings.Builder
	want := expected(build)
	for _, address := range want.resources {
		if address != without {
			fmt.Fprintf(&log, "%s: Creation complete after 1s [id=x]\n", address)
		}
	}
	for _, address := range want.reads {
		if "data."+address != without {
			fmt.Fprintf(&log, "data.%s: Read complete after 0s [id=x]\n", address)
		}
	}
	return log.String()
}

func TestRecordNeedsEveryAddress(t *testing.T) {
	hw := &hwRun{dir: t.TempDir(), onSwitches: slices.Clone(hwBuildOn)}
	pools := hw.builds()
	for _, off := range []string{"instance_group", "vpc_peering", "file_store"} {
		pools[off] = false
	}
	for _, tc := range []struct{ full, pools string }{
		{},
		{full: `k0rdent_subnet.this["storage"]`},
		{full: `k0rdent_vpc_security_groups.this["hosts"]`},
		{full: `k0rdent_vpc_peering.this["hosts-to-cluster"]`},
		{full: `data.k0rdent_project_quota.this[0]`},
		{full: `data.k0rdent_effective_security_groups.owned["hosts"]`},
		{full: `data.k0rdent_security_groups.vpc_default["cluster"]`},
		{pools: `k0rdent_kubernetes_cluster.this[0]`},
		{pools: `data.k0rdent_vpc.owned["cluster"]`},
	} {
		write(t, filepath.Join(hw.dir, "real", fullEverything+"-apply.log"), applyLog(hw.builds(), tc.full))
		write(t, filepath.Join(hw.dir, "real", hardwareMetadataDir+"-apply.log"), applyLog(pools, tc.pools))
		want := ""
		if tc.full != "" {
			want = fullEverything + " " + tc.full
		} else if tc.pools != "" {
			want = hardwareMetadataDir + " " + tc.pools
		}
		if got := strings.Join(hw.uncovered(), " | "); got != want {
			t.Errorf("left out %q, want %q", got, want)
		}
	}
	off := &hwRun{dir: t.TempDir(), onSwitches: []string{"network", "security_group"}, layout: PoolWalkthroughLayout{Skip: "no cluster"}}
	write(t, filepath.Join(off.dir, "real", fullEverything+"-apply.log"), applyLog(off.builds(), ""))
	if got := off.uncovered(); len(got) != 0 {
		t.Errorf("a run of the networks alone needs %v", got)
	}
}

// A role on one project can't read the organization, so neither side may try.
func TestReservedServersLeaveTheOrganizationReadsOut(t *testing.T) {
	for _, tc := range []struct {
		source string
		reads  bool
	}{{"", true}, {poolcapacity.OrgMachines, false}} {
		t.Run(tc.source, func(t *testing.T) {
			t.Setenv(poolcapacity.SourceSetting, tc.source)
			t.Setenv("TF_VAR_read_organization", "true")
			hw := &hwRun{r: &tfRun{}, onSwitches: []string{"cluster"}}
			side := hw.runners(tools{})
			for _, env := range [][]string{hw.r.env, side("fake", "", "", "", 0).env, side("real", "", "", "", 0).env} {
				if slices.Contains(env, "TF_VAR_read_organization=false") == tc.reads || slices.Contains(env, "TF_VAR_read_organization=true") {
					t.Errorf("a side of the run doesn't match read_organization = %t", tc.reads)
				}
			}
			want := expected(hw.builds())
			for _, read := range []string{"organization.this[0]", "project_quota.this[0]", "tenant_quota.this[0]"} {
				if slices.Contains(want.reads, resourceName(read)) != tc.reads {
					t.Errorf("the record needs %s: %t, want %t", read, !tc.reads, tc.reads)
				}
			}
			if slices.Contains(want.checks, "data."+resourceName("organization.this[0]")) != tc.reads {
				t.Errorf("a plan needs the organization's check: %t, want %t", !tc.reads, tc.reads)
			}
		})
	}
}

// A journal that can't be written has no line for its step.
func TestRecordNeedsEveryStepInBothJournals(t *testing.T) {
	hw := &hwRun{dir: t.TempDir(), onSwitches: slices.Clone(hwBuildOn), layout: PoolWalkthroughLayout{Primary: "w", Control: "cp", Initial: 1, Grown: 2}}
	journal := func(side string, without string) {
		var lines strings.Builder
		for _, step := range hw.expectedSteps(side == "real") {
			if step != without {
				lines.WriteString(step + " 0\n")
			}
		}
		write(t, filepath.Join(hw.dir, side, "steps"), lines.String())
	}
	for _, tc := range []struct{ side, without string }{{"", ""}, {"fake", "look"}, {"real", fullEverything + "-destroy"},
		{"real", fullEverything + "-pool-grow-worker"}, {"real", nodeLocalStep}, {"fake", hardwareMetadataDir + "-replan"},
		{"real", workerServers}, {"real", growServers}} {
		journal("fake", "")
		journal("real", "")
		want := []string(nil)
		if tc.side != "" {
			journal(tc.side, tc.without)
			want = []string{tc.side + "/" + tc.without}
		}
		if got := hw.missingSteps(); !slices.Equal(got, want) {
			t.Errorf("missing %v, want %v", got, want)
		}
	}
}

func TestResultsNameTheInputsThatCameFromTheShell(t *testing.T) {
	t.Setenv("REAL_API_HARDWARE_TEST_LOOPBACK", "")
	t.Setenv(envVar("POLL_INTERVAL"), "7s")
	t.Setenv(envVar("OPERATION_TIMEOUT"), "5h")
	if got := providerInputs(); got != "operation limit 5h, poll interval 10s" {
		t.Errorf("provider inputs %q", got)
	}
	for _, name := range append(slices.Clone(storageVariables), "TF_VAR_cluster_type_id") {
		t.Setenv(name, "")
	}
	if got := storageInputs(); got != "the example's own" {
		t.Errorf("storage inputs %q with nothing set", got)
	}
	t.Setenv("TF_VAR_storage_class_name", "other")
	if got := storageInputs(); got != "storage_class_name=other" {
		t.Errorf("storage inputs %q", got)
	}
}

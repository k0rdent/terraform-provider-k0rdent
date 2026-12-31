package realapi

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestHardwareRepeatsTerraformReads(t *testing.T) {
	for _, tc := range []struct {
		name         string
		action       tfAction
		first        string
		repeat, pass bool
	}{
		{"busy plan", tfAction{operation: tfPlan}, quotaBusy, true, true},
		{"busy apply", tfAction{operation: tfApply}, quotaBusy, true, true},
		{"busy destroy", tfAction{operation: tfDestroy}, quotaBusy, true, true},
		{"refused", tfAction{operation: tfPlan}, badQuota, false, false},
		{"saved apply", tfAction{operation: tfApply, file: "saved.tfplan"}, quotaBusy, false, false},
		{"never recovers", tfAction{operation: tfPlan}, quotaBusy, true, false},
		{"late VPC", tfAction{operation: tfApply}, "k0rdent_network.this[0]: Creation complete after 1s [id=x]\ndata.k0rdent_network.this[0]: Read complete after 0s [id=x]\n" + vpcLags, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			side := filepath.Join(dir, "real")
			if err := os.Mkdir(side, 0o700); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(dir, "first"), tc.first)
			script := `if [ "$1" = show ] && [ -e show ]; then cat show; exit 0; fi
if [ ! -e called ] || [ -e always ]; then
  touch called
  cat first
  exit 1
fi
exit 0`
			if tc.name == "never recovers" {
				write(t, filepath.Join(dir, "always"), "")
			}
			r := &tfRun{o: newOutput(io.Discard, io.Discard), dir: side, results: filepath.Join(dir, "results"),
				bin:      testTerraformCLI(t, stub(t, t.TempDir(), "tf", script)),
				hardware: true, readRetry: retryWindow{limit: 300 * time.Millisecond, pause: 5 * time.Millisecond}}
			if tc.name == "late VPC" {
				write(t, filepath.Join(dir, "show"), retryVPCState)
				r.env = retryVPCEnvironment(t, 200)
			}
			step := fullEverything + "-apply"
			err := r.step(t.Context(), step, dir, tc.action)
			if (err == nil) != tc.pass {
				t.Fatalf("step error = %v, want pass %t", err, tc.pass)
			}
			tries, globErr := filepath.Glob(filepath.Join(side, step+"-try-*.log"))
			if globErr != nil || (len(tries) > 0) != tc.repeat {
				t.Fatalf("retry logs = %v, %v", tries, globErr)
			}
			if tc.repeat && readText(tries[0]) != tc.first {
				t.Errorf("first failure was not kept in %s", tries[0])
			}
			code := "0"
			if !tc.pass {
				code = "1"
			}
			if got := readText(filepath.Join(side, "steps")); got != step+" "+code+"\n" {
				t.Errorf("journal = %q", got)
			}
			results := readText(r.results)
			if strings.Count(results, "\n") != 1 || tc.repeat && !strings.Contains(results, "after "+strconv.Itoa(len(tries))+" earlier") {
				t.Errorf("results = %q", results)
			}
			if tc.name == "late VPC" {
				checkRetryCoverage(t, dir)
			}
		})
	}
}

func checkRetryCoverage(t *testing.T, dir string) {
	t.Helper()
	hw := &hwRun{dir: dir}
	if got := hw.covered(); len(got) != 1 || got[0] != "k0rdent_network" {
		t.Errorf("coverage = %v", got)
	}
	for _, missing := range hw.missingFromLog(fullEverything, map[string]bool{"network": true}) {
		if strings.HasSuffix(missing, " k0rdent_network.this[0]") || strings.HasSuffix(missing, " data.k0rdent_network.this[0]") {
			t.Errorf("first try supplied coverage for %s", missing)
		}
	}
}

func TestHardwareDoesNotRetryACommandLimit(t *testing.T) {
	t.Setenv(commandLimitVariable, "1")
	t.Setenv(killGraceVariable, "1")
	dir := t.TempDir()
	write(t, filepath.Join(dir, "first"), quotaBusy)
	script := `if [ -e called ]; then exit 0; fi
touch called
trap 'exit 1' INT
cat first
while :; do :; done`
	r := &tfRun{o: newOutput(io.Discard, io.Discard), dir: dir, ownGroup: true,
		bin: testTerraformCLI(t, stub(t, t.TempDir(), "tf", script)), hardware: true,
		readRetry: retryWindow{limit: 2 * time.Second, pause: time.Millisecond}}
	if err := r.step(t.Context(), "plan", dir, tfAction{operation: tfPlan}); err == nil {
		t.Fatal("plan that reached its limit passed on a retry")
	}
	if _, err := os.Stat(filepath.Join(dir, "plan-try-1.log")); !os.IsNotExist(err) {
		t.Fatalf("limited command was retried: %v", err)
	}
}

func TestHardwareDoesNotRetryPastDeadline(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "first"), quotaBusy)
	r := &tfRun{o: newOutput(io.Discard, io.Discard), dir: dir,
		bin:      testTerraformCLI(t, stub(t, t.TempDir(), "tf", "cat first; exit 1")),
		hardware: true, until: time.Now().Add(time.Second),
		readRetry: retryWindow{limit: time.Minute, pause: 2 * time.Second}}
	if err := r.step(t.Context(), "plan", dir, tfAction{operation: tfPlan}); err == nil {
		t.Fatal("busy read passed")
	}
	if _, err := os.Stat(filepath.Join(dir, "plan-try-1.log")); !os.IsNotExist(err) {
		t.Fatalf("step retried past the deadline: %v", err)
	}
}

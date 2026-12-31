package realapi

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func TestWalkthroughRecordsBlockedReplan(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	examples := filepath.Join(root, "examples")
	if err := os.MkdirAll(filepath.Join(examples, "full"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(examples, "full", "terraform.tfvars"), []byte("build = {\n  cluster = true\n  instance_group = true\n  file_store = true\n  vpc_peering = true\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(root, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "terraform.tfvars"), []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(runDir, "full-everything-replan.log"), 0o700); err != nil {
		t.Fatal(err)
	}
	succeeds, err := exec.LookPath("true")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	o := newOutput(&out, &out)
	runner := &tfRun{o: o, bin: testTerraformCLI(t, succeeds), dir: runDir, env: testKindPoolCatalog(t, fakePoolMetadataType)}
	w := walkthroughRun{runner: runner, examples: examples, mode: kindFake, prefix: "test"}
	w.pick.Region = "local"
	err = w.run(context.Background(), fullEverything)
	if err == nil || !strings.Contains(err.Error(), "full-everything-replan.log") {
		t.Errorf("walkthrough discarded the blocked replan: %v\n%s", err, readText(filepath.Join(runDir, "full-everything-tfvars.log")))
	}
	steps, readErr := os.ReadFile(filepath.Join(runDir, "steps"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	for _, want := range []string{"full-everything-apply 0", "full-everything-replan 1", "full-everything-destroy 0"} {
		if !strings.Contains(string(steps), want) {
			t.Errorf("step journal lacks %q:\n%s", want, steps)
		}
	}
	if passed(o, runDir, "walkthrough") {
		t.Error("walkthrough passed without a successful replan")
	}
}

func TestPassedRejectsUnreadableSteps(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	o := newOutput(&out, &out)
	if passed(o, t.TempDir(), "walkthrough") {
		t.Errorf("walkthrough passed with no readable step journal: %s", out.String())
	}
}

func TestPassedRequiresStepEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, journal string
		want          bool
	}{
		{name: "empty"},
		{name: "whitespace", journal: " \n\t\n"},
		{name: "successful step", journal: "look 0\n", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "steps"), []byte(tc.journal), 0o600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if got := passed(newOutput(&out, &out), dir, "walkthrough"); got != tc.want {
				t.Errorf("passed = %t, want %t. Output: %s", got, tc.want, out.String())
			}
		})
	}
}

func TestStepRecordsProcessStartFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var out bytes.Buffer
	r := &tfRun{o: newOutput(&out, &out), dir: dir}
	if err := r.step(context.Background(), "broken", dir, tfAction{operation: tfApply}); err == nil {
		t.Fatal("a missing Terraform binary started")
	}
	steps, err := os.ReadFile(filepath.Join(dir, "steps"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(steps)) != "broken 1" {
		t.Errorf("steps = %q, want the failed process start", steps)
	}
}

func catalogResponse(body string) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestListAllHonorsReportedTotal(t *testing.T) {
	t.Run("stop at the reported total", func(t *testing.T) {
		calls := 0
		all, err := listAll(t.Context(), "items", func(context.Context, int) (*http.Response, error) {
			calls++
			if calls == 1 {
				return catalogResponse(`{"items":[{"id":"row"}],"totalCount":1}`)
			}
			return catalogResponse(`{"items":[],"totalCount":1}`)
		})
		if err != nil || len(all) != 1 || calls != 1 {
			t.Fatalf("reported total returned %d rows after %d calls, err=%v", len(all), calls, err)
		}
	})

	t.Run("reject an early empty page", func(t *testing.T) {
		all, err := listAll(t.Context(), "items", func(context.Context, int) (*http.Response, error) {
			return catalogResponse(`{"items":[],"totalCount":1}`)
		})
		if err == nil || !strings.Contains(err.Error(), "0 of 1 reported rows") {
			t.Fatalf("an empty page before the reported total returned %d rows, err=%v", len(all), err)
		}
	})

	t.Run("empty page fallback without a total", func(t *testing.T) {
		calls := 0
		all, err := listAll(t.Context(), "items", func(context.Context, int) (*http.Response, error) {
			calls++
			if calls == 1 {
				return catalogResponse(`{"items":[{"id":"row"}]}`)
			}
			return catalogResponse(`{"items":[]}`)
		})
		if err != nil || len(all) != 1 || calls != 2 {
			t.Fatalf("empty-page fallback returned %d rows after %d calls, err=%v", len(all), calls, err)
		}
	})
}

func TestListAllRejectsTruncatedReportedCatalog(t *testing.T) {
	calls := 0
	rows := strings.Repeat(`{"id":"row"},`, 99) + `{"id":"row"}`
	all, err := listAll(t.Context(), "items", func(context.Context, int) (*http.Response, error) {
		calls++
		return catalogResponse(fmt.Sprintf(`{"items":[%s],"totalCount":5001}`, rows))
	})
	if err == nil || !strings.Contains(err.Error(), "50 pages") || len(all) != 5000 || calls != 50 {
		t.Fatalf("truncated catalog returned %d rows after %d calls, err=%v", len(all), calls, err)
	}
}

func TestLiveOutputReadsOnlyStdout(t *testing.T) {
	for _, outputExit := range []int{0, 7} {
		t.Run(fmt.Sprintf("exit %d", outputExit), func(t *testing.T) {
			repo := t.TempDir()
			write(t, filepath.Join(repo, "examples/live/main.tf"), "")
			bin := t.TempDir()
			stub(t, bin, "go", `case "$1" in env) echo test ;; build) while [ $# -gt 0 ]; do [ "$1" = -o ] && { : > "$2"; break; }; shift; done ;; esac`)
			tf := stub(t, bin, "tf", fmt.Sprintf(`case "$1" in
  version) echo "Terraform v1.99.0" ;;
  apply) printf '%%s' '`+testLiveState("00000000-0000-4000-8000-000000000001")+`' > terraform.tfstate ;;
  output) case "$*" in
    *worker_nodes*) printf 0 ;;
    *project*) printf '{"id":"p1"}'; printf '2026-12-08T00:00:00 [INFO] Terraform log\n' >&2; exit %d ;;
    *) printf '{}' ;;
  esac ;;
  state) exit 1 ;;
  destroy) exit 1 ;;
esac
exit 0`, outputExit))
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			clean(t, "TF_BIN", tf, provider.EnvVar("ENDPOINT"), "https://example.invalid", provider.EnvVar("REGION"), "r1", provider.EnvVar("PROJECT"), "p1",
				provider.EnvVar("API_KEY"), "dummy-not-a-secret", "LIVE_CONFIRM", "example.invalid", "LIVE_UPGRADE", "0", "LIVE_MINT_PACE", "0")
			code, out := runMain(t, repo, "live", "run")
			if code == 0 {
				t.Fatalf("the fixture passed unexpectedly:\n%s", out)
			}
			if outputExit != 0 {
				if !strings.Contains(out, "terraform output project failed with exit 7") || strings.Contains(out, "could not read the project output: invalid character") {
					t.Errorf("a failed output command was decoded instead of rejected:\n%s", out)
				}
				return
			}
			if !strings.Contains(out, "could not remove the cluster from state") || strings.Contains(out, "could not read the project output") {
				t.Errorf("the valid project JSON did not decode:\n%s", out)
			}
			log := readText(filepath.Join(repo, ".live", "output-project.txt"))
			if !strings.Contains(log, "[INFO] Terraform log") || strings.Contains(log, `{"id":"p1"}`) {
				t.Errorf("the output log does not contain stderr alone: %q", log)
			}
		})
	}
}

func TestFixtureClaimTypeError(t *testing.T) {
	repo := t.TempDir()
	write(t, filepath.Join(repo, "examples/live/storage/main.tf"), readText("../../examples/live/storage/main.tf"))
	bin := t.TempDir()
	stub(t, bin, "go", `case "$1" in env) echo test ;; build) while [ $# -gt 0 ]; do [ "$1" = -o ] && { : > "$2"; break; }; shift; done ;; esac`)
	tf := stub(t, bin, "tf", `case "$1" in
  version) echo "Terraform v1.99.0" ;;
  output) printf '{"namespace":7,"name":"claim","volume":"vol-1","storage_class":"fast"}' ;;
  plan) exit 1 ;;
  destroy) exit 1 ;;
esac
exit 0`)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	clean(t, "TF_BIN", tf, provider.EnvVar("ENDPOINT"), "https://example.invalid", provider.EnvVar("REGION"), "r1", provider.EnvVar("PROJECT"), "p1",
		provider.EnvVar("API_KEY"), "dummy-not-a-secret", "LIVE_CONFIRM", "example.invalid", "LIVE_CLUSTER", "tf-live-claim-type-error", "LIVE_MINT_PACE", "0")
	code, out := runMain(t, repo, "storage", "run")
	if code == 0 {
		t.Fatalf("invalid claim output passed:\n%s", out)
	}
	decodeWarning := strings.Contains(out, "could not read the claim output")
	boundPass := strings.Contains(readText(filepath.Join(repo, ".live", "storage", "results.txt")), "PASS  bound")
	if !decodeWarning || boundPass {
		t.Errorf("decode warning=%v, bound PASS=%v; invalid claim output must fail the bound step\n%s", decodeWarning, boundPass, out)
	}
}

func TestStorageOutputReadsOnlyStdout(t *testing.T) {
	for _, outputExit := range []int{0, 7} {
		t.Run(fmt.Sprintf("exit %d", outputExit), func(t *testing.T) {
			repo := t.TempDir()
			write(t, filepath.Join(repo, "examples/live/storage/main.tf"), readText("../../examples/live/storage/main.tf"))
			bin := t.TempDir()
			stub(t, bin, "go", `case "$1" in env) echo test ;; build) while [ $# -gt 0 ]; do [ "$1" = -o ] && { : > "$2"; break; }; shift; done ;; esac`)
			tf := stub(t, bin, "tf", fmt.Sprintf(`case "$1" in
  version) echo "Terraform v1.99.0" ;;
  output) printf '{"namespace":"demo","name":"claim","volume":"vol-1","storage_class":"fast"}'; printf '2026-12-08T00:00:00 [INFO] Terraform log\n' >&2; exit %d ;;
  plan) exit 1 ;;
  destroy) exit 1 ;;
esac
exit 0`, outputExit))
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			clean(t, "TF_BIN", tf, provider.EnvVar("ENDPOINT"), "https://example.invalid", provider.EnvVar("REGION"), "r1", provider.EnvVar("PROJECT"), "p1",
				provider.EnvVar("API_KEY"), "dummy-not-a-secret", "LIVE_CONFIRM", "example.invalid", "LIVE_CLUSTER", "tf-live-storage-output", "LIVE_MINT_PACE", "0")
			code, out := runMain(t, repo, "storage", "run")
			if code == 0 {
				t.Fatalf("the fixture passed unexpectedly:\n%s", out)
			}
			if outputExit != 0 {
				if !strings.Contains(out, "terraform output claim failed with exit 7") || strings.Contains(out, "could not read the claim output: invalid character") {
					t.Errorf("a failed output command was decoded instead of rejected:\n%s", out)
				}
				return
			}
			if !strings.Contains(out, "demo/claim bound to vol-1 through class fast") || strings.Contains(out, "could not read the claim output") {
				t.Errorf("the valid claim JSON did not decode:\n%s", out)
			}
			log := readText(filepath.Join(repo, ".live", "storage", "output-claim.txt"))
			if !strings.Contains(log, "[INFO] Terraform log") || strings.Contains(log, `"volume":"vol-1"`) {
				t.Errorf("the output log does not contain stderr alone: %q", log)
			}
		})
	}
}

func TestFixtureNamedBackup(t *testing.T) {
	dir := t.TempDir()
	named := filepath.Join(dir, "terraform.tfstate.before-upgrade.backup")
	numeric := filepath.Join(dir, "terraform.tfstate.3.backup")
	write(t, named, "user-named snapshot")
	write(t, numeric, "numeric backup")
	removeState(dir)
	if _, err := os.Stat(numeric); !os.IsNotExist(err) {
		t.Errorf("numeric backup survived cleanup: %v", err)
	}
	if got := readText(named); got != "user-named snapshot" {
		t.Errorf("named backup removed or changed: %q", got)
	}
}

func TestStateCleanupPreservesNamedSnapshots(t *testing.T) {
	dir := t.TempDir()
	removed := []string{
		"terraform.tfstate",
		"terraform.tfstate.backup",
		"terraform.tfstate.1.backup",
		"terraform.tfstate.2.backup",
		".terraform.lock.hcl",
	}
	for _, name := range removed {
		write(t, filepath.Join(dir, name), name)
	}
	write(t, filepath.Join(dir, "tfdata/state"), "runner data")
	saved := filepath.Join(dir, "terraform.tfstate.saved")
	write(t, saved, "named snapshot")

	removeState(dir, "tfdata", ".terraform.lock.hcl")

	for _, name := range removed {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("%s survives cleanup or returned an unexpected error: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "tfdata")); !os.IsNotExist(err) {
		t.Errorf("the runner data directory survives cleanup or returned an unexpected error: %v", err)
	}
	if got := readText(saved); got != "named snapshot" {
		t.Errorf("the named snapshot was removed or changed: %q", got)
	}
}

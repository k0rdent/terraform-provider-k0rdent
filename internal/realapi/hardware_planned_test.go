package realapi

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

const createsPlan = `{"format_version":"1.2","variables":{"secret":{"value":"secret"}},
"resource_changes":[
{"mode":"managed","type":"k0rdent_subnet","address":"k0rdent_subnet.this","change":{"actions":["create"],"after":{"region":"r","project":"p","id":"sub","network":"net","secret":"secret"}}},
{"mode":"managed","type":"k0rdent_vpc_peering","address":"k0rdent_vpc_peering.this","change":{"actions":["delete","create"],"after":{"vpc":"east","remote_vpc":"west","create_token":"peering-token"}}},
{"mode":"managed","type":"k0rdent_vpc_security_groups","address":"k0rdent_vpc_security_groups.this","change":{"actions":["create"],"after":{"vpc":"east","security_groups":["secret"]}}},
{"mode":"data","type":"ignored_data","address":"data.ignored_data.this","change":{"actions":["create"]}},
{"mode":"managed","type":"ignored_update","address":"ignored_update.this","change":{"actions":["update"]}}]}`

func hardwarePlannedStub(t *testing.T, script string) (walkthroughRun, string) {
	t.Helper()
	root := t.TempDir()
	side := filepath.Join(root, "real")
	dir := filepath.Join(side, fullEverything)
	write(t, filepath.Join(dir, "plan.json"), createsPlan)
	o := newOutput(io.Discard, io.Discard)
	r := &tfRun{o: o, dir: side, results: filepath.Join(root, "results.txt"), hardware: true,
		bin: testTerraformCLI(t, stub(t, t.TempDir(), "tf", script)), lost: map[string]bool{}}
	hw := &hwRun{o: o, dir: root, results: r.results, r: r}
	w := walkthroughRun{runner: r, mode: hwReal, hw: hw, pick: walkthrough.Picks{Region: "r", Project: "p"}}
	return w, dir
}

func TestHardwareWritesPlannedCreatesBeforePlainApply(t *testing.T) {
	w, dir := hardwarePlannedStub(t, `case "$1" in
plan) touch planned.tfplan ;;
show) cat plan.json ;;
apply) test ! -e planned.tfplan && test -s ../planned.json && cp ../planned.json seen.json && test "$#" -eq 4 || exit 1 ;;
esac`)
	for _, step := range []string{"first", "second"} {
		if step == "second" {
			write(t, filepath.Join(dir, "plan.json"), strings.ReplaceAll(createsPlan, `"id":"sub"`, `"id":"sub-next"`))
		}
		if err := w.apply(t.Context(), step, dir); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(w.runner.dir, "planned.json")
	record := readText(path)
	if record != readText(filepath.Join(dir, "seen.json")) {
		t.Fatal("apply read a different record")
	}
	for _, want := range []string{`"name":"sub"`, "sub-next", "peering-token", "k0rdent_vpc_security_groups", `"project":"p"`, `"region":"r"`, `"network":"net"`, `"remote_vpc":"west"`, `"vpc":"east"`} {
		if !strings.Contains(strings.ReplaceAll(record, " ", ""), want) {
			t.Errorf("planned.json lacks %q: %s", want, record)
		}
	}
	for _, forbidden := range []string{"secret", "ignored_data", "ignored_update"} {
		if strings.Contains(record, forbidden) {
			t.Errorf("planned.json contains %q: %s", forbidden, record)
		}
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("planned.json mode = %v, %v", info, err)
	}
	if got := readText(filepath.Join(w.runner.dir, "first-planned", "steps")); got != "plan 0\n" {
		t.Errorf("quiet plan journal = %q", got)
	}
	if output := readText(w.runner.results); strings.Count(output, "\n") != 2 || strings.Contains(output, "planned") {
		t.Errorf("results include the quiet plan: %q", output)
	}
}

func TestHardwareDoesNotApplyWithoutPlannedEvidence(t *testing.T) {
	for _, badPlan := range []bool{false, true} {
		w, dir := hardwarePlannedStub(t, `case "$1" in
plan) touch planned.tfplan; if [ -e refuse ]; then echo refused-plan; exit 1; fi ;;
show) cat plan.json ;;
apply) touch applied ;;
esac`)
		if badPlan {
			write(t, filepath.Join(dir, "refuse"), "")
		} else if err := os.Mkdir(filepath.Join(w.runner.dir, "planned.json"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := w.apply(t.Context(), "create", dir); err == nil {
			t.Fatal("apply passed without planned evidence")
		}
		if !strings.Contains(readText(w.runner.results), "FAIL  real/create") {
			t.Errorf("apply failure not reported: %s", readText(w.runner.results))
		}
		for _, file := range []string{"applied", "planned.tfplan"} {
			if _, err := os.Stat(filepath.Join(dir, file)); !os.IsNotExist(err) {
				t.Errorf("%s remains: %v", file, err)
			}
		}
		if badPlan && !strings.Contains(readText(filepath.Join(w.runner.dir, "create-planned", "plan.log")), "refused-plan") {
			t.Error("failed plan log was lost")
		}
	}
}

func TestHardwareReportsPlannedCreatesWhenApplyLosesState(t *testing.T) {
	for _, tc := range []struct {
		name, state   string
		destroy, want bool
	}{
		{"missing", "", false, true},
		{"empty", "", false, true},
		{"half", `{"version":4,"resources":[`, false, true},
		{"good", `{"version":4,"resources":[]}`, false, false},
		{"good, then destroyed", `{"version":4,"resources":[]}`, true, false},
		{"missing, then destroyed", "", true, true},
		{"half, then destroyed", `{"version":4,"resources":[`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, dir := hardwarePlannedStub(t, `case "$1" in
plan) touch planned.tfplan ;;
show) cat plan.json ;;
apply) kill -KILL "$$" ;;
destroy) echo '{"version":4,"resources":[]}' >terraform.tfstate ;;
esac`)
			err := w.apply(t.Context(), "create", dir)
			if err == nil {
				t.Fatal("killed apply passed")
			}
			if !strings.HasPrefix(tc.name, "missing") {
				write(t, filepath.Join(dir, "terraform.tfstate"), tc.state)
			}
			if tc.destroy {
				if destroyErr := w.runner.step(t.Context(), "destroy", dir, tfAction{operation: tfDestroy}); destroyErr != nil {
					t.Fatal(destroyErr)
				}
			}
			t.Setenv("REAL_API_KEEP", "1")
			w.hw.finish(t.Context(), nil, &err)
			if got := readText(w.runner.results); strings.Contains(got, "FAIL  left over real/"+fullEverything) != tc.want {
				t.Errorf("leftover verdict = %q", got)
			} else if tc.want {
				for _, want := range []string{"k0rdent_subnet sub", "network=net", "k0rdent_vpc_peering peering-token", "remote_vpc=west", "state can't tell which exist"} {
					if !strings.Contains(got, want) {
						t.Errorf("leftover verdict lacks %q: %s", want, got)
					}
				}
			}
			if !strings.Contains(err.Error(), "exited") {
				t.Errorf("apply error was replaced: %v", err)
			}
			if tc.want {
				var passed error
				w.hw.finish(t.Context(), nil, &passed)
				if passed == nil || errors.Is(passed, err) {
					t.Errorf("a run with unaccounted objects returned %v", passed)
				}
			}
		})
	}
}

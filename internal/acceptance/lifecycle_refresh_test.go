package acceptance

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const refreshPlan = "refresh-only.tfplan"

// Each apply gets its own assertion so an expected failure leaves the rest
// of the scenario, its cleanup, and the golden comparison active.
func (tr *lifecycleTrace) checkRefreshOnly(apply []string) {
	tr.t.Helper()
	tr.t.Run(fmt.Sprintf("refresh-after-step-%d", tr.step), func(t *testing.T) {
		args := []string{"plan", "-refresh-only", "-detailed-exitcode", "-input=false", "-no-color", "-out=" + refreshPlan}
		out, err := tr.refreshOnlyOutput(args)
		if err == nil {
			return
		}
		code := -1
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		}
		if code == 2 {
			changes, inspectErr := refreshStateChanges(filepath.Join(tr.c.dir, refreshPlan))
			t.Logf("refresh-only state changes: %v (inspection: %v)", changes, inspectErr)
			if inspectErr == nil {
				if bug := expectedRefreshFailure(tr.name, tr.step, changes, string(out)); bug != "" {
					t.Skipf("step %d (%s): %s (exit 2)\n%s", tr.step, tr.configLabel, bug, out)
				}
			}
		}
		t.Errorf("step %d (%s), after terraform %s: terraform %s exited %d, want 0 (%v)\n%s",
			tr.step, tr.configLabel, strings.Join(apply, " "), strings.Join(args, " "), code, err, out)
	})
}

// refreshEditScenarios are the scenarios whose response edit stays on for
// the refresh-only plan, each with what the edit stands for. There, the edit
// is the simulated platform's own answer to every read of the failed cluster,
// which the stand-in can't give. The apply and the refresh both read that
// platform, so dropping the edit would make the refresh read another one.
// Every other scenario's edit is dropped, so the refresh reads the stand-in
// as it is. With every edit dropped, only cancelled-create-failure's refresh
// changes, and only in the private `failed_read` its edit sets. A kept edit
// hides changes only in the fields it rewrites, and
// TestAccLifecycle_RefreshKeepsDriftOutsideAnEdit shows drift in any other
// field still fails the check.
var refreshEditScenarios = map[string]string{
	"cancelled-create-failure": "every failed read reports the create `CANCELLED`",
}

// The refresh plan stays outside the golden trace and runs without the
// scenario's intercepts, which hold or answer requests in the stand-in's
// place. It drops the scenario's response edit too, unless the scenario is
// in refreshEditScenarios. Its reads still advance the fake.
func (tr *lifecycleTrace) refreshOnlyOutput(args []string) ([]byte, error) {
	_, keepEdit := refreshEditScenarios[tr.name]
	tr.mu.Lock()
	edit, intercept := tr.edit, tr.intercept
	tr.intercept = nil
	if !keepEdit {
		tr.edit = nil
	}
	tr.mu.Unlock()
	defer func() {
		tr.mu.Lock()
		tr.edit, tr.intercept = edit, intercept
		tr.mu.Unlock()
	}()
	return tr.command(args...).CombinedOutput()
}

func expectedRefreshFailure(scenario string, step int, changes []string, output string) string {
	const noChanges = "No changes. Your infrastructure still matches the configuration."
	if strings.Contains(output, noChanges) {
		switch {
		case step == 3 && scenario == "adopt-absent",
			step == 2 && (scenario == "adopt-creating" || scenario == "adopt-failed"),
			step == 1 && scenario == "destroy-after-vpc-release":
			// Terraform v1.17.1 decides Applyable in internal/terraform/context_plan.go:966
			// using ManagedResourcesEqual, which compares data resources too
			// (internal/states/state_equal.go:78-84). The raw AttrsJSON comparison
			// (internal/states/instance_object_src.go:197) treats compact refresh JSON
			// and indented state JSON as unequal. backend_plan.go:149 and
			// command/plan.go:142 turn Applyable into exit 2.
			// Repro with only data "terraform_remote_state" "local", backend = "local",
			// and config = { path = "empty.tfstate" }, where empty.tfstate contains
			// {"version":4,"terraform_version":"1.17.1","serial":1,"lineage":"repro","outputs":{},"resources":[]}.
			// After init and apply, plan -refresh-only -detailed-exitcode prints
			// "No changes" and exits 2. Compacting terraform.tfstate's JSON
			// whitespace before planning changes the exit code to 0.
			if len(changes) == 0 {
				return "Terraform reports a dirty refresh-only plan with identical stored resources and outputs"
			}
		}
	}
	return ""
}

// A refresh-only exit 2 can concern private state that the CLI does not
// print. Compare the saved plan's pre-refresh and refreshed state so a step
// with an expected failure still fails if another field changes.
func refreshStateChanges(path string) ([]string, error) {
	diff, err := refreshStateDiff(path)
	if err != nil {
		return nil, err
	}
	changes := slices.Collect(maps.Keys(diff))
	slices.Sort(changes)
	return changes, nil
}

// refreshChange is one field a refresh-only plan changes: its JSON value
// before the refresh and after it, nil where the field is unset.
type refreshChange struct{ before, after json.RawMessage }

// refreshStateDiff is every field the saved refresh-only plan at path
// changes, with its value before and after the refresh.
func refreshStateDiff(path string) (map[string]refreshChange, error) {
	plan, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	defer plan.Close()
	before, err := refreshStateFields(&plan.Reader, "tfstate-prev")
	if err != nil {
		return nil, err
	}
	after, err := refreshStateFields(&plan.Reader, "tfstate")
	if err != nil {
		return nil, err
	}
	diff := make(map[string]refreshChange)
	for key := range before {
		if !bytes.Equal(before[key], after[key]) {
			diff[key] = refreshChange{before: before[key], after: after[key]}
		}
	}
	for key := range after {
		if _, ok := before[key]; !ok {
			diff[key] = refreshChange{after: after[key]}
		}
	}
	return diff, nil
}

func refreshStateFields(plan *zip.Reader, filename string) (map[string]json.RawMessage, error) {
	f, err := plan.Open(filename)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var state struct {
		Resources []struct {
			Module, Mode, Type, Name, Provider string
			Instances                          []map[string]json.RawMessage
		}
		Outputs map[string]json.RawMessage
	}
	if err := json.NewDecoder(f).Decode(&state); err != nil {
		return nil, err
	}
	fields := make(map[string]json.RawMessage)
	for name, output := range state.Outputs {
		fields["output."+name] = output
	}
	for _, r := range state.Resources {
		providerJSON, marshalErr := json.Marshal(r.Provider)
		if marshalErr != nil {
			return nil, fmt.Errorf("encode provider for %s.%s: %w", r.Type, r.Name, marshalErr)
		}
		for _, instance := range r.Instances {
			prefix := strings.Join([]string{r.Mode, r.Type, r.Name}, ".")
			if r.Module != "" {
				prefix = r.Module + "." + prefix
			}
			for _, index := range []string{"index_key", "deposed"} {
				if id := instance[index]; len(id) > 0 {
					prefix += "[" + string(id) + "]"
				}
			}
			fields[prefix+".provider"] = providerJSON
			for key, value := range instance {
				switch key {
				case "attributes", "private":
					if err := addRefreshFields(fields, prefix+"."+key+".", key, value); err != nil {
						return nil, err
					}
				default:
					fields[prefix+"."+key] = value
				}
			}
		}
	}
	return fields, nil
}

func addRefreshFields(fields map[string]json.RawMessage, prefix, key string, value json.RawMessage) error {
	if key == "private" {
		var decoded []byte
		if err := json.Unmarshal(value, &decoded); err != nil {
			return err
		}
		value = decoded
	}
	if len(value) == 0 {
		return nil
	}
	var attrs map[string]json.RawMessage
	if err := json.Unmarshal(value, &attrs); err != nil {
		return err
	}
	for k, v := range attrs {
		// A previously null attribute and an omitted attribute are equivalent.
		if !bytes.Equal(v, []byte("null")) {
			fields[prefix+k] = v
		}
	}
	return nil
}

// The refresh-only plan of a scenario in refreshEditScenarios keeps its
// response edit, which hides changes only in what the edit rewrites. A
// cluster kept after the CANCELLED failure refreshes clean with that edit,
// and then a `display_name` changed on the platform, a field the edit leaves
// alone, still fails the check.
func TestAccLifecycle_RefreshKeepsDriftOutsideAnEdit(t *testing.T) {
	fakeOnly(t, "it rewrites the fake's answers and changes the cluster behind the provider")
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const scenario = "cancelled-create-failure"
	if _, kept := refreshEditScenarios[scenario]; !kept {
		t.Fatalf("%s no longer keeps its edit for the refresh", scenario)
	}
	tr := newLifecycleTrace(t, scenario)
	const name = "lc-refresh-drift-outside-edit"
	path := clusterAPIPath(name)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	tr.setEdit(cancelledFailureEdit(path))
	tr.config("keep with a cancelled failure", importedFailed(name, createFails, keepCreate))
	tr.expect(0, "apply", "-auto-approve")
	if err := patchFake(path, `{"displayName":"`+createFails+` changed out of band"}`); err != nil {
		t.Fatal(err)
	}
	args := []string{"plan", "-refresh-only", "-detailed-exitcode", "-input=false", "-no-color", "-out=" + refreshPlan}
	out, err := tr.refreshOnlyOutput(args)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 2 {
		t.Fatalf("the refresh-only plan after the out-of-band change ended with %v, want exit 2:\n%s", err, out)
	}
	changes, err := refreshStateChanges(filepath.Join(tr.c.dir, refreshPlan))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"managed." + clusterType + ".test.attributes.display_name"}; !slices.Equal(changes, want) {
		t.Errorf("the refresh-only plan changed %v, want %v:\n%s", changes, want, out)
	}
	tr.setEdit(nil)
	tr.expect(0, "destroy", "-auto-approve")
}

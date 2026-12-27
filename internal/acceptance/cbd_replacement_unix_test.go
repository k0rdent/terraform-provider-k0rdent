//go:build unix

package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// A create_before_destroy replacement with an unchanged body sends a create
// for the id the old object still holds. Whatever the create does with the
// conflict, the destroy of the deposed copy must not delete the object the
// replacement ends up with. That holds when a failing dependent or a SIGINT
// leaves the deposed copy for the next apply's new provider process too.
func TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject(t *testing.T) {
	fakeOnly(t, "it reads the fake object past the provider after the replacement")
	t.Parallel()
	t.Run("cluster/fixed-token/interrupted-claim", checkInterruptedCBDClaim)
	for _, tc := range cbdReplacementCases() {
		for _, token := range []bool{false, true} {
			modes := []string{"replace", "saved-plan", "dependent-fails", "sigint"}
			if token {
				modes = append(modes, "taint", "triggered")
			}
			for _, mode := range modes {
				name := fmt.Sprintf("%s/%s/%s", tc.name, map[bool]string{false: "no-token", true: "fixed-token"}[token], mode)
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					checkUnchangedCBDReplacement(t, tc, token, mode)
				})
			}
		}
	}
}

type cbdReplacementCase struct {
	generatedCreateCase
	cluster bool
}

func cbdReplacementCases() []cbdReplacementCase {
	out := []cbdReplacementCase{{generatedCreateCase: generatedCreateCase{name: "cluster", resource: clusterType, collection: clusterCollection}, cluster: true}}
	for _, tc := range generatedCreateCases() {
		out = append(out, cbdReplacementCase{generatedCreateCase: tc})
	}
	return out
}

func checkUnchangedCBDReplacement(t *testing.T, tc cbdReplacementCase, token bool, mode string) {
	t.Helper()
	c := newCLIRun(t)
	short := map[bool]string{false: "n", true: "t"}[token] + mode[:2]
	id := "acc-cbd-" + strings.ReplaceAll(tc.name, "security-group", "sg") + "-" + short
	parentMode := "cbd-" + short
	if tc.parent != "" {
		parentMode += "-" + tc.name
	}
	tc.generatedCreateCase = applyReplacementParent(tc.generatedCreateCase, c, parentMode)
	recorder := newPipelineRecorder(t, endpoint)
	c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
	var variable, input string
	if token {
		variable, input = claimTokenVariable, claimTokenInput
		c.addEnv("TF_VAR_create_token", id+"-token")
	}
	lifecycle := "  lifecycle {\n    create_before_destroy = true\n"
	if mode == "triggered" {
		lifecycle += "    replace_triggered_by = [terraform_data.trigger]\n"
	}
	lifecycle += "  }\n"
	const trigger = "\nresource \"terraform_data\" \"trigger\" { input = %q }\n"
	marker := filepath.Join(c.dir, "fail-now")
	dependent := ""
	switch mode {
	case "dependent-fails":
		dependent = cbdDependent(tc.resource, fmt.Sprintf("if [ -f %q ]; then exit 1; fi", marker))
	case "sigint":
		dependent = cbdDependent(tc.resource, fmt.Sprintf("if [ -f %q ]; then kill -INT $PPID; sleep 5; fi", marker))
	}

	api := tc.collection + "/" + id
	var body string
	if tc.cluster {
		api = clusterAPIPath(id)
		body = claimClusterConfig("test", id, "acceptance", 1, input+lifecycle)
		t.Cleanup(func() { cancelAndRemoveFromFake(t, id) })
	} else {
		body = generatedCreateConfig(tc.resource, id, input+fmt.Sprintf("  id = %q\n", id)+tc.fields+lifecycle, false)
		t.Cleanup(func() { removeGeneratedCreateFixture(t, api) })
	}
	config := func(trig string) string {
		cfg := tc.parent + variable + body + dependent
		if mode == "triggered" {
			cfg += fmt.Sprintf(trigger, trig)
		}
		return cfg
	}
	c.write(config("original"))
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	uid := liveFakeUID(t, api)
	address := tc.resource + ".test"

	args := []string{"apply", "-auto-approve", "-no-color"}
	switch mode {
	case "taint":
		c.must("taint", address)
	case "triggered":
		c.write(config("changed"))
	case "saved-plan":
		c.must("plan", "-no-color", "-out=replacement.tfplan", "-replace="+address)
		args = []string{"apply", "-no-color", "replacement.tfplan"}
	case "dependent-fails", "sigint":
		writeFile(t, marker, "x")
		args = append(args, "-replace="+address)
	default:
		args = append(args, "-replace="+address)
	}
	gated := token && dependent != "" && (tc.cluster || tc.name == "network")
	var original string
	if gated {
		original = liveReceipt(t, api)
		checkCBDRows(t, c, address, id, uid, original, "")
	}
	mark := recorder.mark()
	out, code := c.runCode(args...)
	if gated {
		if code == 0 {
			t.Fatal("the dependent did not stop replacement")
		}
		if mode == "sigint" {
			requireCBDInterrupt(t, out)
		} else {
			mustSay(t, "dependent failure", out, "local-exec")
		}
		current := liveReceipt(t, api)
		if current == original {
			t.Fatal("the successful claim did not rotate its receipt")
		}
		checkCBDRows(t, c, address, id, uid, current, original)
	}
	if dependent != "" {
		t.Logf("CBD181 %s token=%v mode=%s: first apply exit=%d deposed=%v outcome=%q", tc.name, token, mode, code,
			strings.Contains(c.must("state", "pull"), `"deposed":`), cbdOutcome(out))
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
		out, code = c.runCode("apply", "-auto-approve", "-no-color")
		if code != 0 {
			t.Fatalf("the follow-up after the stopped replacement exited %d:\n%s", code, out)
		}
	}
	var deletes []int
	for _, row := range recorder.snapshot()[mark:] {
		if row.method == http.MethodDelete && row.path == api {
			deletes = append(deletes, row.status)
		}
	}
	t.Logf("CBD181 %s token=%v mode=%s: exit=%d deletes=%v outcome=%q", tc.name, token, mode, code, deletes, cbdOutcome(out))

	if len(deletes) != 0 {
		t.Errorf("the replacement sent DELETE %s with statuses %v, want none (exit %d):\n%s", api, deletes, code, out)
	}
	if token && dependent != "" && (tc.cluster || tc.adoptsExisting) {
		mustSay(t, "the apply after the stopped replacement", out, "The replacement adopted the same")
	}
	if got := liveFakeUID(t, api); got != uid {
		t.Fatalf("after the replacement %s reads UID %q, want the original %q (exit %d, DELETEs %v):\n%s", api, got, uid, code, deletes, out)
	}
	if mode == "taint" && code != 0 {
		c.must("untaint", address)
	}
	state := c.must("state", "pull")
	if strings.Contains(state, `"deposed":`) {
		t.Errorf("state keeps a deposed copy after the replacement:\n%s", out)
	}
	mustSay(t, "state after the replacement", c.must("state", "show", "-no-color", address), id)
	if held := c.heldUID(address); held != "" && held != uid {
		t.Errorf("state holds UID %q, want %q", held, uid)
	}
	// A later apply and plan must leave the object alone too.
	out, code = c.runCode("apply", "-auto-approve", "-no-color")
	if code != 0 {
		t.Fatalf("the last follow-up exited %d:\n%s", code, out)
	}
	c.must("plan", "-detailed-exitcode", "-no-color")
	if got := liveFakeUID(t, api); got != uid {
		t.Fatalf("the apply after the replacement left %s reading UID %q, want %q (exit %d):\n%s", api, got, uid, code, out)
	}
	if gated {
		checkCBDRows(t, c, address, id, uid, liveReceipt(t, api), "")
		checkCBDRequests(t, recorder.snapshot()[mark:], api)
		t.Log("CBD empty plan", t.Name())
	}
}

func checkInterruptedCBDClaim(t *testing.T) {
	fakeOnly(t, "it interrupts the replacement during its Create RPC")
	t.Parallel()
	const id = "acc-cbd-interrupted-claim"
	c := newCLIRun(t)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, id) })
	recorder := newPipelineRecorder(t, endpoint)
	c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
	c.addEnv("TF_VAR_create_token", id+"-token")
	body := claimClusterConfig("test", id, createsSlowly, 1, claimTokenInput+`  on_create_timeout = "keep"
  lifecycle {
    create_before_destroy = true
  }
`)
	body = strings.Replace(body, `create = "10m"`, `create = "1s"`, 1)
	c.write(claimTokenVariable + body)
	c.destroyOnCleanup()
	out, code := c.runCode("apply", "-auto-approve", "-no-color")
	if code != 0 {
		t.Fatalf("initial kept create exited %d:\n%s", code, out)
	}
	api := clusterAPIPath(id)
	uid := liveFakeUID(t, api)
	address := clusterType + ".test"
	original := liveReceipt(t, api)
	checkCBDRows(t, c, address, id, uid, original, "")
	mustSay(t, "kept create", out, "The cluster is still being created")
	c.must("plan", "-no-color", "-out=replacement.tfplan", "-replace="+address)

	mark := recorder.mark()
	// The first cluster read after the successful SSH access check is
	// the wait poll. A lookup or confirmation must never open this gate.
	gate := recorder.holdAcceptedWrite(t, http.MethodGet, api)
	gate.after = api + "/ssh-access"
	recorder.setResponseEdit(func(resp *http.Response) error {
		return editClusterRead(resp, api, func(row map[string]any) int {
			row["state"] = "creating"
			return http.StatusOK
		})
	})
	out, err := c.runWithCoreFirstInterruption(c.signalAfterCoreFirst(gate.accepted, func(cmd *exec.Cmd, coreExited <-chan struct{}) {
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			t.Errorf("interrupt the replacement create: %v", err)
		}
		close(gate.release)
		<-coreExited
	}), "apply", "-input=false", "-no-color", "replacement.tfplan")
	if err == nil {
		t.Fatalf("the interrupted replacement succeeded:\n%s", out)
	}
	requireCBDInterrupt(t, out)
	recorder.setResponseEdit(nil)
	if liveReceipt(t, api) != original || liveFakeUID(t, api) != uid {
		t.Fatal("interruption changed the original object")
	}
	// A failed Create with null state can restore the old current row.
	// If Core kept it deposed instead, the next apply sees an empty address.
	retry := []string{"apply", "-auto-approve", "-no-color"}
	if strings.Contains(c.must("state", "pull"), `"deposed":`) {
		checkCBDRows(t, c, address, id, uid, "", original)
	} else {
		checkCBDRows(t, c, address, id, uid, original, "")
		retry = append(retry, "-replace="+address)
	}
	checkCBDRequests(t, recorder.snapshot()[mark:], api)
	awaitFakeState(t, api, "active")
	c.write(claimTokenVariable + strings.Replace(body, `create = "1s"`, `create = "10m"`, 1))
	out, code = c.runCode(retry...)
	if code != 0 {
		t.Fatalf("the retry after the interrupted claim exited %d:\n%s", code, out)
	}
	c.must("plan", "-detailed-exitcode", "-no-color")
	if got := liveFakeUID(t, api); got != uid {
		t.Fatalf("the converged replacement changed the UID to %q, want %q", got, uid)
	}
	current := liveReceipt(t, api)
	if current == original {
		t.Fatal("retry failed to transfer the receipt")
	}
	checkCBDRows(t, c, address, id, uid, current, "")
	checkCBDRequests(t, recorder.snapshot()[mark:], api)
	t.Log("CBD empty plan", t.Name())
}

func requireCBDInterrupt(t *testing.T, out string) {
	t.Helper()
	if !hasCBDInterrupt(out) {
		t.Fatalf("missing interrupt diagnostic: %s", out)
	}
}

func checkCBDRequests(t *testing.T, rows []pipelineRequest, api string) {
	t.Helper()
	for _, row := range rows {
		if row.method == http.MethodDelete && row.path == api || row.method == http.MethodPost && row.path == api+"/cancel" {
			t.Fatalf("destructive replacement request: %+v", row)
		}
	}
}

func liveReceipt(t *testing.T, api string) string {
	t.Helper()
	status, body, err := readFakeStore(api)
	var got struct{ Tags map[string]string }
	const key = "terraform-provider-k0rdent/create-receipt"
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &got) != nil || got.Tags[key] == "" {
		t.Fatalf("missing live receipt for %s", api)
	}
	return got.Tags[key]
}

func checkCBDRows(t *testing.T, c *cliRun, address, id, uid, current, old string) {
	t.Helper()
	var state struct {
		Resources []struct {
			Type, Name string
			Instances  []struct {
				Deposed    string
				Private    []byte
				Attributes struct{ ID string }
			}
		}
	}
	if err := json.Unmarshal([]byte(c.must("state", "pull")), &state); err != nil {
		t.Fatal(err)
	}
	want := map[bool]string{}
	if current != "" {
		want[false] = current
	}
	if old != "" {
		want[true] = old
	}
	for _, resource := range state.Resources {
		if resource.Type+"."+resource.Name != address {
			continue
		}
		for _, row := range resource.Instances {
			deposed := row.Deposed != ""
			var keys map[string][]byte
			var held, receipt string
			if row.Attributes.ID != id || json.Unmarshal(row.Private, &keys) != nil || json.Unmarshal(keys["uid"], &held) != nil || held != uid ||
				json.Unmarshal(keys["derived_ownership_receipt"], &receipt) != nil || receipt == "" || receipt != want[deposed] {
				t.Fatalf("unexpected identity or receipt at %s (deposed=%t)", address, deposed)
			}
			delete(want, deposed)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing %d expected rows for %s", len(want), address)
	}
}

func cbdDependent(resource, command string) string {
	return fmt.Sprintf(`
resource "terraform_data" "after" {
  depends_on = [%s.test]
  lifecycle {
    replace_triggered_by = [%s.test]
  }
  provisioner "local-exec" {
    command = %q
  }
}
`, resource, resource, command)
}

// liveFakeUID reads the object's UID from the fake store without advancing its
// teardown, and fails if it is gone or on its way out.
func liveFakeUID(t *testing.T, api string) string {
	t.Helper()
	status, body, err := readFakeStore(api)
	if err != nil || status != http.StatusOK {
		t.Fatalf("reading %s: HTTP %d %v", api, status, err)
	}
	var got struct{ UID, State string }
	if err := json.Unmarshal(body, &got); err != nil || got.UID == "" {
		t.Fatalf("%s names no uid: %s %v", api, body, err)
	}
	if got.State == "deleting" {
		t.Fatalf("%s is being deleted: %s", api, body)
	}
	return got.UID
}

func cbdOutcome(out string) string {
	var seen []string
	for _, line := range []string{
		"The replacement adopted the same",
		"already exists",
		"matches the original create token",
		"its create token matches",
		"The create token derives an ID already held in state",
		"Apply complete!",
	} {
		if strings.Contains(out, line) {
			seen = append(seen, line)
		}
	}
	return strings.Join(seen, " | ")
}

func hasCBDInterrupt(out string) bool {
	for line := range strings.SplitSeq(out, "\n") {
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "error: execution halted", "error: operation interrupted", "interrupt received.":
			return true
		}
	}
	return false
}

func TestCBDRequiresInterruptionDiagnostic(t *testing.T) {
	t.Parallel()
	timeout := "Error: Cluster acc-cbd-interrupted-claim timed out waiting for the operation to settle"
	if hasCBDInterrupt(timeout) {
		t.Fatal("a timeout mentioning the resource ID passed as an interruption")
	}
	for _, message := range []string{"Error: execution halted", "Interrupt received.", "Error: operation interrupted"} {
		if !hasCBDInterrupt(timeout + "\n" + message + "\n") {
			t.Errorf("missed %q", message)
		}
	}
}

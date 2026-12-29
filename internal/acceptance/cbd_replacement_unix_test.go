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
			if token && tc.parent == "" {
				modes = append(modes, "dependent-fails"+unpaired)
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

// unpaired marks a recovery whose refresh reads the two rows as they come.
const unpaired = "-unpaired"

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

// untagged reports a kind without tags. There a create token proves only the ID
// that comes from it, and these tests configure the ID.
func (tc cbdReplacementCase) untagged() bool {
	return tc.resource == fileStoreType || tc.resource == projectType
}

// cbdRun is one object under create_before_destroy, with its requests recorded.
type cbdRun struct {
	*cliRun
	recorder           *pipelineRecorder
	id, api, address   string
	uid, mode          string
	ordinary           bool // The next refresh isn't told how to order its reads.
	config             func(trigger, input string) string
	marker, dependents string
}

func checkUnchangedCBDReplacement(t *testing.T, tc cbdReplacementCase, token bool, mode string) {
	t.Helper()
	r := newCBDRun(t, tc, token, mode)
	r.write(r.config("original", ""))
	r.destroyOnCleanup()
	r.must("apply", "-auto-approve")
	r.uid = liveFakeUID(t, r.api)
	switch {
	case r.dependents == "":
		r.replaces()
	case !token:
		r.refusesWithoutProof()
	case tc.untagged():
		r.refusesWithoutProof()
		r.write(r.config("original", "  "+adoptLine(r.uid)+"\n"))
		r.keepsTheTakenObject()
	case tc.parent != "":
		r.takesItBack()
		r.losesTheTakenObject()
	default:
		r.keepsTheTakenObject()
	}
	t.Log("CBD empty plan", t.Name())
}

func newCBDRun(t *testing.T, tc cbdReplacementCase, token bool, mode string) *cbdRun {
	t.Helper()
	c := newCLIRun(t)
	short := map[bool]string{false: "n", true: "t"}[token] + mode[:2]
	mode, ordinary := strings.CutSuffix(mode, unpaired)
	if ordinary {
		short += "u"
	}
	id := "acc-cbd-" + strings.ReplaceAll(tc.name, "security-group", "sg") + "-" + short
	parentMode := "cbd-" + short
	if tc.parent != "" {
		parentMode += "-" + tc.name
	}
	tc.generatedCreateCase = applyReplacementParent(tc.generatedCreateCase, c, parentMode)
	r := &cbdRun{cliRun: c, recorder: newPipelineRecorder(t, endpoint), id: id, api: tc.collection + "/" + id,
		address: tc.resource + ".test", mode: mode, ordinary: ordinary, marker: filepath.Join(c.dir, "fail-now")}
	c.addEnv(provider.EnvVar("ENDPOINT"), r.recorder.endpoint)
	var variable, tokenInput string
	if token {
		variable, tokenInput = claimTokenVariable, claimTokenInput
		c.addEnv("TF_VAR_create_token", id+"-token")
	}
	lifecycle := "  lifecycle {\n    create_before_destroy = true\n"
	trigger := ""
	switch mode {
	case "triggered":
		lifecycle += "    replace_triggered_by = [terraform_data.trigger]\n"
		trigger = "\nresource \"terraform_data\" \"trigger\" {\n  input = %q\n}\n"
	case "dependent-fails":
		r.dependents = cbdDependent(tc.resource, fmt.Sprintf("if [ -f %q ]; then exit 1; fi", r.marker))
	case "sigint":
		r.dependents = cbdDependent(tc.resource, fmt.Sprintf("if [ -f %q ]; then kill -INT $PPID; sleep 5; fi", r.marker))
	}
	lifecycle += "  }\n"
	if tc.cluster {
		t.Cleanup(func() { cancelAndRemoveFromFake(t, id) })
	} else {
		t.Cleanup(func() { removeGeneratedCreateFixture(t, r.api) })
	}
	r.config = func(changed, input string) string {
		body := claimClusterConfig("test", id, "acceptance", 1, tokenInput+input+lifecycle)
		if !tc.cluster {
			body = generatedCreateConfig(tc.resource, id, tokenInput+input+fmt.Sprintf("  id = %q\n", id)+tc.fields+lifecycle, false)
		}
		cfg := tc.parent + variable + body + r.dependents
		if trigger != "" {
			cfg += fmt.Sprintf(trigger, changed)
		}
		return cfg
	}
	return r
}

// replaces runs the whole replacement in one apply. The create may be refused,
// but nothing may be written.
func (r *cbdRun) replaces() {
	r.t.Helper()
	args := []string{"apply", "-auto-approve"}
	switch r.mode {
	case "taint":
		r.must("taint", r.address)
	case "triggered":
		r.write(r.config("changed", ""))
	case "saved-plan":
		r.must("plan", "-out=replacement.tfplan", "-replace="+r.address)
		args = []string{"apply", "replacement.tfplan"}
	default:
		args = append(args, "-replace="+r.address)
	}
	mark := r.recorder.mark()
	out, code := r.runCode(args...)
	r.t.Logf("the replacement exited %d", code)
	if got := liveFakeUID(r.t, r.api); got != r.uid {
		r.t.Fatalf("after the replacement %s reads UID %q, want the original %q (exit %d):\n%s", r.api, got, r.uid, code, out)
	}
	if r.mode == "taint" && code != 0 {
		r.must("untaint", r.address)
	}
	r.settles(mark, out)
}

// stops replaces the object while the dependent resource stops the apply.
func (r *cbdRun) stops() (string, int) {
	r.t.Helper()
	writeFile(r.t, r.marker, "x")
	out, code := r.runCode("apply", "-auto-approve", "-replace="+r.address)
	if err := os.Remove(r.marker); err != nil {
		r.t.Fatal(err)
	}
	return out, code
}

// refusesWithoutProof attempts a replacement without evidence that the
// configuration owns the object. The create must fail, the old row must remain
// current, and the next plan must request no replacement.
func (r *cbdRun) refusesWithoutProof() {
	r.t.Helper()
	mark := r.recorder.mark()
	out, code := r.stops()
	if code != 1 {
		r.t.Fatalf("a replacement without a proof exited %d, want 1:\n%s", code, out)
	}
	mustSay(r.t, "a replacement without a proof", out, "already exists", adoptLine(r.uid))
	if marks := cbdMarks(r.t, r.cliRun, r.address, r.id, r.uid, false); marks[false] != "" {
		r.t.Fatalf("the refused replacement took the object over:\n%s", out)
	}
	r.settles(mark, r.must("apply", "-auto-approve"))
}

// stopsAfterTheTakeover interrupts apply after the new row takes ownership and
// before Terraform deletes the old copy. Both rows remain in state. The
// function returns the new row's takeover mark.
func (r *cbdRun) stopsAfterTheTakeover() string {
	r.t.Helper()
	before := cbdMarks(r.t, r.cliRun, r.address, r.id, r.uid, false)
	mark := r.recorder.mark()
	out, code := r.stops()
	if code == 0 {
		r.t.Fatal("the dependent did not stop replacement")
	}
	if r.mode == "sigint" {
		requireCBDInterrupt(r.t, out)
	} else {
		mustSay(r.t, "dependent failure", out, "local-exec")
	}
	checkCBDRequests(r.t, r.recorder.snapshot()[mark:], r.api)
	after := cbdMarks(r.t, r.cliRun, r.address, r.id, r.uid, false, true)
	if after[true] != before[false] || after[false] <= after[true] {
		r.t.Fatalf("the new row has mark %q and the old copy %q, which had %q before:\n%s", after[false], after[true], before[false], out)
	}
	return after[false]
}

// keepsTheTakenObject runs the next apply after a stopped replacement. Its new
// provider process has to leave the object to the row that took it over. Unless
// it's an ordinary run, the two rows are refreshed side by side, so the old one is
// sure to see the new one. An ordinary run can plan the old copy first. Then it
// may lose the object, but only after the plan's warning.
func (r *cbdRun) keepsTheTakenObject() {
	r.t.Helper()
	taken := r.stopsAfterTheTakeover()
	mark := r.recorder.mark()
	paired := func() {}
	if !r.ordinary {
		paired = r.recorder.pairReads(r.t, r.api)
	}
	out := r.must("apply", "-auto-approve")
	paired()
	if r.ordinary && strings.Contains(out, olderRowWarning) {
		r.checkLoss(mark, out)
		return
	}
	mustSay(r.t, "the apply after the stopped replacement", out, "The replacement adopted the same")
	r.settles(mark, out)
	if marks := cbdMarks(r.t, r.cliRun, r.address, r.id, r.uid, false); marks[false] != taken {
		r.t.Errorf("the row that's left has mark %q, want %q of the one that took the object over", marks[false], taken)
	}
}

// takesItBack tests the recovery suggested by the plan for a resource with a
// parent. While the new row waits for its parent, Terraform can plan deletion
// of the old copy without seeing the new row. See checkUnseenRow.
func (r *cbdRun) takesItBack() {
	r.t.Helper()
	r.stopsAfterTheTakeover()
	mark := r.recorder.mark()
	mustSay(r.t, "the plan after the stopped replacement", r.must("plan"),
		"This plan can delete an object that another row keeps", r.uid, "terraform state rm", "the same `create_token`")
	r.must("state", "rm", r.address)
	r.settles(mark, r.must("apply", "-auto-approve"))
}

// losesTheTakenObject runs apply despite the warning. It expects one delete
// followed by recreation on the subsequent apply.
func (r *cbdRun) losesTheTakenObject() {
	r.t.Helper()
	r.stopsAfterTheTakeover()
	mark := r.recorder.mark()
	r.checkLoss(mark, r.must("apply", "-auto-approve"))
}

// checkLoss checks an apply whose plan couldn't see both rows.
func (r *cbdRun) checkLoss(mark int, out string) {
	r.t.Helper()
	deletes := 0
	for _, row := range r.recorder.snapshot()[mark:] {
		if row.method == http.MethodDelete && row.path == r.api {
			deletes++
		}
	}
	checkUnseenRow(r.t, r.cliRun, r.address, r.api, r.uid, out, deletes)
}

// settles checks that one row is left with the original object, that a later
// apply and plan leave it alone too, and that nothing was written since mark.
func (r *cbdRun) settles(mark int, out string) {
	r.t.Helper()
	if got := liveFakeUID(r.t, r.api); got != r.uid {
		r.t.Fatalf("after the replacement %s reads UID %q, want the original %q:\n%s", r.api, got, r.uid, out)
	}
	mustSay(r.t, "state after the replacement", r.must("state", "show", r.address), r.id)
	cbdMarks(r.t, r.cliRun, r.address, r.id, r.uid, false)
	out = r.must("apply", "-auto-approve")
	r.must("plan", "-detailed-exitcode")
	if got := liveFakeUID(r.t, r.api); got != r.uid {
		r.t.Fatalf("the apply after the replacement left %s reading UID %q, want %q:\n%s", r.api, got, r.uid, out)
	}
	cbdMarks(r.t, r.cliRun, r.address, r.id, r.uid, false)
	checkCBDRequests(r.t, r.recorder.snapshot()[mark:], r.api)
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
	cbdMarks(t, c, address, id, uid, false)
	mustSay(t, "kept create", out, "The cluster is still being created")
	// From here on only the interrupt may end a create.
	c.write(claimTokenVariable + strings.Replace(body, `create = "1s"`, `create = "10m"`, 1))
	c.must("plan", "-no-color", "-out=replacement.tfplan", "-replace="+address)

	mark := recorder.mark()
	// The provider reads the events only while it waits for the cluster. A
	// lookup or confirmation must never open this gate.
	gate := recorder.holdAcceptedWrite(t, http.MethodGet, api+"/runtime/events")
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
	recorder.disarmResponseGate()
	if err == nil {
		t.Fatalf("the interrupted replacement succeeded:\n%s", out)
	}
	requireCBDInterrupt(t, out)
	recorder.setResponseEdit(nil)
	if liveFakeUID(t, api) != uid {
		t.Fatal("interruption changed the original object")
	}
	// A failed Create with null state can restore the old current row.
	// If Core kept it deposed instead, the next apply sees an empty address.
	retry := []string{"apply", "-auto-approve", "-no-color"}
	deposed := strings.Contains(c.must("state", "pull"), `"deposed":`)
	if !deposed {
		retry = append(retry, "-replace="+address)
	}
	if marks := cbdMarks(t, c, address, id, uid, deposed); marks[deposed] != "" {
		t.Fatal("the interrupted takeover left a mark in the old row")
	}
	checkCBDRequests(t, recorder.snapshot()[mark:], api)
	awaitFakeState(t, api, "active")
	out, code = c.runCode(retry...)
	if code != 0 {
		t.Fatalf("the retry after the interrupted claim exited %d:\n%s", code, out)
	}
	c.must("plan", "-detailed-exitcode", "-no-color")
	if got := liveFakeUID(t, api); got != uid {
		t.Fatalf("the converged replacement changed the UID to %q, want %q", got, uid)
	}
	if marks := cbdMarks(t, c, address, id, uid, false); marks[false] == "" {
		t.Fatal("the retry left the old row, want the one that takes the object over")
	}
	checkCBDRequests(t, recorder.snapshot()[mark:], api)
	t.Log("CBD empty plan", t.Name())
}

func requireCBDInterrupt(t *testing.T, out string) {
	t.Helper()
	if !hasCBDInterrupt(out) {
		t.Fatalf("missing interrupt diagnostic: %s", out)
	}
}

// checkCBDRequests fails on any write to the object or its collection. A
// replacement that keeps its object needs none.
func checkCBDRequests(t *testing.T, rows []pipelineRequest, api string) {
	t.Helper()
	for _, row := range rows {
		if writesTo(row.method, row.path, api) {
			t.Fatalf("a replacement that keeps its object sent %v", row)
		}
	}
}

// cbdMarks checks that the address contains exactly the expected rows with the
// object's ID and UID. The key is false for the current row and true for the
// deposed copy. It returns the takeover marks, using "" for a row with no
// takeover.
// When two rows reference the same object, the row with the greater mark owns
// it.
func cbdMarks(t *testing.T, c *cliRun, address, id, uid string, deposed ...bool) map[bool]string {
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
	marks, rows := map[bool]string{}, 0
	for _, resource := range state.Resources {
		if resource.Type+"."+resource.Name != address {
			continue
		}
		for _, row := range resource.Instances {
			rows++
			held, mark := privateText(t, row.Private, "uid"), privateText(t, row.Private, "taken_over")
			if row.Attributes.ID != id || held != uid {
				t.Fatalf("%s (deposed=%t) holds ID %q and UID %q, want %q and %q", address, row.Deposed != "", row.Attributes.ID, held, id, uid)
			}
			marks[row.Deposed != ""] = mark
		}
	}
	for _, want := range deposed {
		if _, found := marks[want]; !found {
			t.Fatalf("state holds no row with deposed=%t at %s", want, address)
		}
	}
	if rows != len(deposed) {
		t.Fatalf("state holds %d rows at %s, want %d", rows, address, len(deposed))
	}
	return marks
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

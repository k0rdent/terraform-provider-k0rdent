//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const (
	serialRows      = "-parallelism=1"
	laterRowError   = "This plan would delete an object that this address keeps"
	olderRowWarning = "This plan can delete an object that another address keeps"
)

func TestAccTwoRows_RefusesToDeleteWhatTheOlderRowKeeps(t *testing.T) {
	fakeOnly(t, "it orders the refresh of two rows for one object against the fake")
	t.Parallel()
	for _, tc := range orderedRowKinds("acc-row-keep") {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := removeLaterRow(t, tc, "acc-row-keep-"+tc.name)
			out := r.refuses("apply", "-auto-approve", serialRows)
			mustSay(t, "the refused plan", out, r.kind.resource+".b will be destroyed")
			followTwoRowsAdvice(t, r.c, out, r.kind.resource+".b")
			got := slices.DeleteFunc(r.kind.addresses(r.c), func(address string) bool {
				return address == securityGroupType+".gate"
			})
			if !slices.Equal(got, []string{r.kind.resource + ".a"}) {
				t.Fatalf("state holds %v, want a alone for %s", got, r.id)
			}
			r.requireBoundUID(r.kind.resource+".a", r.uid)
			r.requireKept()
			r.c.must("plan", "-detailed-exitcode", serialRows)
		})
	}
}

func TestAccTwoRows_DestroyWithALaterRow(t *testing.T) {
	fakeOnly(t, "it destroys an object two addresses hold against the fake")
	t.Parallel()
	for _, mode := range []string{"no-refresh", "serial-no-refresh", "saved-no-refresh"} {
		for _, tc := range orderedRowKinds("acc-row-destroy-" + mode) {
			if !testsOrderedDestroy(tc.resource) {
				continue
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				r := removeLaterRow(t, tc, "acc-row-destroy-"+mode+"-"+tc.name)
				r.refuses("destroy", "-auto-approve", serialRows)
				r.refuses("plan", "-destroy", serialRows, "-out=x.tfplan")
				r.destroys(mode)
			})
		}
	}
}

// TestAccTwoRows_AStoppedReplacementKeepsItsObject stops a replacement after the
// new row took the object over. The next apply has to drop the old copy alone,
// also when it plans the copy before it sees the new row.
func TestAccTwoRows_AStoppedReplacementKeepsItsObject(t *testing.T) {
	fakeOnly(t, "it stops a replacement that takes an object over against the fake")
	t.Parallel()
	for mode, flags := range map[string][]string{"serial": {serialRows}, "parallel": nil} {
		for _, tc := range orderedRowKinds("acc-row-stay-" + mode) {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				r := stopOrderedReplacement(t, tc, "acc-row-stay-"+mode+"-"+tc.name)
				gate := r.c.heldUID(securityGroupType + ".gate")
				r.c.must(append([]string{"apply", "-auto-approve"}, flags...)...)
				r.requireKept()
				if rows := r.c.rowsAt(tc.resource + ".test"); len(rows) != 1 {
					t.Fatalf("the address holds %+v, want one row", rows)
				}
				r.requireBoundUID(tc.resource+".test", r.uid)
				r.c.must(append([]string{"plan", "-detailed-exitcode"}, flags...)...)
				if got := r.c.heldUID(securityGroupType + ".gate"); got == "" || got != gate {
					t.Errorf("the other object has UID %q, want %q", got, gate)
				}
			})
		}
	}
}

func TestAccTwoRows_AStoppedReplacementStillDestroys(t *testing.T) {
	fakeOnly(t, "it destroys an object held by a stopped replacement against the fake")
	t.Parallel()
	for _, mode := range []string{"plain", "serial", "serial-no-refresh", "saved"} {
		for _, tc := range orderedRowKinds("acc-row-split-" + mode) {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				r := stopOrderedReplacement(t, tc, "acc-row-split-"+mode+"-"+tc.name)
				out := r.c.must("plan", serialRows)
				mustSay(t, "plan of the stopped replacement", out, olderRowWarning, r.uid)
				r.requireNoLaterRowError(out)
				r.requireKept()
				r.destroys(mode)
			})
		}
	}
}

// TestAccTwoRows_TheKeptRowsUpdate checks that updating the new state entry
// sends no write. It covers ignored settings, targeting, and another provider alias.
func TestAccTwoRows_TheKeptRowsUpdate(t *testing.T) {
	fakeOnly(t, "it stops a replacement that takes an object over against the fake")
	t.Parallel()
	for _, tc := range orderedRowKinds("acc-row-update") {
		if tc.resource != networkType && tc.resource != clusterType {
			continue
		}
		address := tc.resource + ".test"
		const lifecycle = "create_before_destroy = true"
		for mode, edit := range map[string]struct{ old, new, more, flag string }{
			"plain":  {},
			"ignore": {old: lifecycle, new: lifecycle + "\n    ignore_changes = all"},
			"target": {flag: "-target=" + address},
			"alias": {old: "  lifecycle {\n    " + lifecycle, new: "  provider = k0rdent.other\n  lifecycle {\n    " + lifecycle,
				more: "provider \"k0rdent\" {\n  alias = \"other\"\n}\n"},
		} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				r := stopOrderedReplacement(t, tc, "acc-row-update-"+mode+"-"+tc.name)
				if edit.old != "" {
					file := filepath.Join(r.c.dir, "main.tf")
					whole, err := os.ReadFile(file)
					if err != nil {
						t.Fatal(err)
					}
					// The gate has no provider of its own, so only the kind's block has the alias.
					at := strings.Index(string(whole), fmt.Sprintf("resource %q", tc.resource))
					if at < 0 || !strings.Contains(string(whole)[at:], edit.old) {
						t.Fatalf("no %q in the block:\n%s", edit.old, whole)
					}
					writeFile(t, file, formatHCL(edit.more+string(whole)[:at]+strings.Replace(string(whole)[at:], edit.old, edit.new, 1)))
				}
				before := len(r.recorder.snapshot())
				flags := []string{serialRows}
				if edit.flag != "" {
					flags = append(flags, edit.flag)
				}
				out := r.c.must(append([]string{"plan", "-out=kept.tfplan"}, flags...)...)
				mustSay(t, "the plan", out, address+" will be updated in-place")
				r.c.must("apply", serialRows, "kept.tfplan")
				r.requireKept()
				for _, request := range r.recorder.snapshot()[before:] {
					if request.method != http.MethodGet && !strings.HasSuffix(request.path, "/auth/token") {
						t.Errorf("the update sent %s %s", request.method, request.path)
					}
				}
				r.requireBoundUID(address, r.uid)
				if rows := r.c.rowsAt(address); len(rows) != 1 {
					t.Fatalf("the address holds %+v, want one row", rows)
				}
				r.c.must(append([]string{"plan", "-detailed-exitcode"}, flags...)...)
			})
		}
	}
}

// A data source that waits for the new row is read in the apply, as for any
// update. A resource that takes a value from it can then be replaced.
func TestAccTwoRows_TheUpdateDefersADataSource(t *testing.T) {
	fakeOnly(t, "it stops a replacement that takes an object over against the fake")
	t.Parallel()
	for _, tc := range orderedRowKinds("acc-row-data") {
		if tc.resource != networkType {
			continue
		}
		name := "acc-row-data-" + tc.name
		r := stopOrderedReplacement(t, tc, name, fmt.Sprintf(`
data %[1]q "later" {
  id         = %[2]q
  depends_on = [%[1]s.test]
}

resource "terraform_data" "follower" {
  triggers_replace = data.%[1]s.later.display_name
}
`, tc.resource, name))
		out := r.c.must("plan", serialRows)
		mustSay(t, "the plan", out, olderRowWarning, "terraform_data.follower must be replaced", "a data source with `depends_on` on this address", "first check that the plan replaces nothing else")
		r.c.must("apply", "-auto-approve", serialRows)
		r.requireKept()
		r.c.must("plan", "-detailed-exitcode", serialRows)
	}
}

// TestAccTwoRows_TheWarningKeepsTheObject follows the warning's advice for the
// plans that the new row's update can't help.
func TestAccTwoRows_TheWarningKeepsTheObject(t *testing.T) {
	fakeOnly(t, "it stops a replacement that takes an object over against the fake")
	t.Parallel()
	for _, tc := range orderedRowKinds("acc-row-warn") {
		if tc.resource != networkType && tc.resource != clusterType {
			continue
		}
		address := tc.resource + ".test"
		t.Run(tc.name+"/no-refresh", func(t *testing.T) {
			t.Parallel()
			r := stopOrderedReplacement(t, tc, "acc-row-warn-nr-"+tc.name)
			out := r.c.must("plan", "-refresh=false", serialRows)
			mustSay(t, "the plan without a refresh", out, olderRowWarning, "If it used `-refresh=false`, plan again without that.")
			r.c.must("plan", "-out=again.tfplan", serialRows)
			r.c.must("apply", serialRows, "again.tfplan")
			r.requireKept()
			r.requireBoundUID(address, r.uid)
			r.c.must("plan", "-detailed-exitcode", serialRows)
		})
		t.Run(tc.name+"/own-address", func(t *testing.T) {
			t.Parallel()
			name := "acc-row-warn-own-" + tc.name
			r := removeLaterRow(t, tc, name)
			later := tc
			later.fields = waitForRowGate(tc.fields)
			r.c.write(tc.parent + orderedRowGate(name) + orderedRowProofData(r, name) + orderedRowBlock(later, "b", name))
			out := r.c.must("plan", serialRows)
			mustSay(t, "the plan that drops the older address", out, olderRowWarning, tc.resource+".a will be destroyed",
				"If this plan destroys another address", "run `terraform state rm` for the address that this plan destroys")
			r.c.must("state", "rm", tc.resource+".a")
			r.c.must("plan", "-detailed-exitcode", serialRows)
			r.requireKept()
			r.requireBoundUID(tc.resource+".b", r.uid)
		})
		t.Run(tc.name+"/triggers", func(t *testing.T) {
			t.Parallel()
			const replaced = "terraform_data.follower will be replaced"
			r := stopOrderedReplacement(t, tc, "acc-row-warn-tr-"+tc.name, fmt.Sprintf(`
resource "terraform_data" "follower" {
  lifecycle {
    replace_triggered_by = [%s]
  }
}
`, address))
			mustSay(t, "the plan with a trigger on the address", r.c.must("plan", serialRows), olderRowWarning, replaced,
				"has this whole address in `replace_triggered_by`", "Name the `id` of this address there instead.")
			file := filepath.Join(r.c.dir, "main.tf")
			whole, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, file, strings.Replace(string(whole), "["+address+"]", "["+address+".id]", 1))
			if out := r.c.must("apply", "-auto-approve", serialRows); strings.Contains(out, replaced) {
				t.Fatalf("a trigger on the ID replaced the follower:\n%s", out)
			}
			r.requireKept()
			writeFile(t, file, string(whole))
			r.c.must("plan", "-detailed-exitcode", serialRows)
		})
	}
}

func orderedRowKinds(prefix string) []generatedCreateCase {
	kinds := generatedCreateCasesUnder(prefix)
	for _, k := range adoptingKinds() {
		if k.resource == clusterType {
			kinds = append(kinds, generatedCreateCase{name: k.name, resource: k.resource, collection: k.collection, fields: k.fields})
		}
	}
	return append(kinds,
		generatedCreateCase{name: "instance-group", resource: instanceGroupType,
			collection: generatedProjectPath + accProject + "/compute/instance-groups",
			fields:     fmt.Sprintf("  cluster_type = %q\n  node_pool = { %q = { size = 1 } }\n", clusterTypeRef, accWorkerPool)},
		generatedCreateCase{name: "webhook", resource: webhookType, collection: generatedWebhooks})
}

func testsOrderedDestroy(resource string) bool {
	return resource == networkType || resource == subnetType || resource == clusterType
}

func orderedRowGate(name string) string {
	gate := adoptingKind{resource: securityGroupType}
	return gate.block("gate", name+"-gate", "") + fmt.Sprintf(`
resource "terraform_data" "gate" {
  depends_on = [%s.gate]
}
`, securityGroupType)
}

func waitForRowGate(fields string) string {
	const dependency = "  depends_on = ["
	// The peering already waits for its VPC's owner.
	if strings.Contains(fields, dependency) {
		return strings.Replace(fields, dependency, dependency+"terraform_data.gate, ", 1)
	}
	return fields + dependency + "terraform_data.gate]\n"
}

func orderedRowBlock(tc generatedCreateCase, label, name string) string {
	proof, fields := orderedRowProof(tc.resource, label, name), tc.fields
	if label == "a" {
		fields = waitForRowGate(fields)
	}
	if tc.resource == webhookType {
		return webhookAdoptions(name, proof+fields, label)
	}
	return fmt.Sprintf("resource %q %q {\n  display_name = %q\n%s%s}\n", tc.resource, label, name, proof, fields)
}

func orderedRowProof(resource, label, name string) string {
	id, token := fmt.Sprintf("%q", name), fmt.Sprintf("%q", "token-"+name)
	if label == "b" {
		id = "terraform_data.proof.output.id"
	}
	const adopt = "  adopt_uid = terraform_data.proof.output.uid\n"
	switch resource {
	case webhookType:
		if label == "b" {
			return adopt
		}
		return ""
	case instanceGroupType:
		if label == "b" {
			return "  id = " + id + "\n" + adopt
		}
		return "  id = " + id + "\n"
	case fileStoreType, projectType:
		if label == "b" {
			token = "terraform_data.proof.output.token"
		}
		return "  create_token = " + token + "\n"
	default:
		return "  id = " + id + "\n  create_token = " + token + "\n"
	}
}

type orderedRows struct {
	c            *cliRun
	kind         adoptingKind
	recorder     *pipelineRecorder
	id, uid, api string
}

func newOrderedRows(t *testing.T, tc generatedCreateCase) *orderedRows {
	t.Helper()
	c := newCLIRun(t)
	recorder, _ := recordGeneratedCreates(t, c, tc.collection)
	t.Cleanup(func() { c.must("destroy", "-auto-approve", "-refresh=false", serialRows) })
	return &orderedRows{c: c, kind: adoptingKind{resource: tc.resource}, recorder: recorder}
}

func removeLaterRow(t *testing.T, tc generatedCreateCase, name string) *orderedRows {
	t.Helper()
	r := newOrderedRows(t, tc)
	a, b := tc.resource+".a", tc.resource+".b"
	base := tc.parent + orderedRowGate(name) + orderedRowBlock(tc, "a", name)
	r.c.write(formatHCL(base))
	r.c.must("apply", "-auto-approve", serialRows)
	r.recordObject(tc.collection, a)

	// Add the proof with b so Terraform hasn't recorded its output yet.
	base += orderedRowProofData(r, name)
	r.c.write(formatHCL(base + orderedRowBlock(tc, "b", name)))
	r.c.must("apply", "-auto-approve", serialRows)
	r.requireBoundUID(a, r.uid)
	r.requireBoundUID(b, r.uid)
	if len(r.c.privateState(a)["taken_over"]) != 0 || len(r.c.privateState(b)["taken_over"]) == 0 {
		t.Fatal("expected only b to have a takeover mark")
	}
	r.c.write(formatHCL(base))
	return r
}

func orderedRowProofData(r *orderedRows, name string) string {
	return fmt.Sprintf(`
resource "terraform_data" "proof" {
  input = { id = %q, uid = %q, token = %q }
}
`, r.id, r.uid, "token-"+name)
}

func stopOrderedReplacement(t *testing.T, tc generatedCreateCase, name string, more ...string) *orderedRows {
	t.Helper()
	r := newOrderedRows(t, tc)
	address := tc.resource + ".test"
	r.c.addEnv("TF_VAR_create_token", name)
	others := strings.Join(more, "")
	base := orderedReplacementConfig(tc, name, "") + others
	r.c.write(formatHCL(base))
	r.c.must("apply", "-auto-approve", serialRows)
	r.recordObject(tc.collection, address)
	if needsAdoptUID(tc.resource) {
		base = orderedReplacementConfig(tc, name, "  "+adoptLine(r.uid)+"\n") + others
	}
	leaveSplitDeposed(t, r.c, base, address, "apply", serialRows)
	return r
}

// needsAdoptUID reports a kind whose replacement can't prove with a create token
// that the object at a configured ID is its own.
func needsAdoptUID(resource string) bool {
	return slices.Contains([]string{webhookType, instanceGroupType, fileStoreType, projectType}, resource)
}

func orderedReplacementConfig(tc generatedCreateCase, name, adopt string) string {
	fields := adopt + waitForRowGate(tc.fields) + "  lifecycle {\n    create_before_destroy = true\n  }\n"
	base := tc.parent + orderedRowGate(name)
	if tc.resource == webhookType {
		return base + webhookAdoptions(name, fields, "test")
	}
	return base + generatedCreateConfig(tc.resource, name, fields+fmt.Sprintf("  id = %q\n", name), tc.resource != instanceGroupType)
}

func (r *orderedRows) recordObject(collection, address string) {
	r.c.t.Helper()
	r.id = r.c.cliInstance(address).Attributes.ID
	r.api = collection + "/" + r.id
	r.uid = r.liveUID()
	r.requireBoundUID(address, r.uid)
}

func (r *orderedRows) liveUID() string {
	t := r.c.t
	t.Helper()
	if r.kind.resource == webhookType {
		row, err := readWebhookRow(r.id)
		if err != nil || row.ID == "" {
			t.Fatalf("reading subscription %s: %v, got ID %q", r.id, err, row.ID)
		}
		return row.ID
	}
	return fakeUID(t, r.api)
}

func (r *orderedRows) requireBoundUID(address, uid string) {
	t := r.c.t
	t.Helper()
	state := r.c.cliInstance(address).Attributes
	bound := state.UID
	if r.kind.resource == webhookType {
		bound = state.ID
	}
	if bound == "" {
		bound = r.c.heldUID(address)
	}
	if state.ID != r.id || bound != uid {
		t.Fatalf("%s holds ID %q and UID %q, want %q and %q", address, state.ID, bound, r.id, uid)
	}
}

func (r *orderedRows) refuses(args ...string) string {
	t := r.c.t
	t.Helper()
	out, code := r.c.runCode(args...)
	if code != 1 {
		t.Fatalf("terraform %v exited %d, want 1:\n%s", args, code, out)
	}
	mustSay(t, "the refused plan", out, "Error: "+laterRowError, r.id, r.uid)
	r.requireKept()
	return out
}

var twoRowsAdvice = regexp.MustCompile(`(?m)^[ \t│]*(terraform state rm '<address>')\r?\n[ \t│]*(terraform apply)\r?$`)

func followTwoRowsAdvice(t *testing.T, c *cliRun, out, address string) {
	t.Helper()
	steps := twoRowsAdvice.FindStringSubmatch(out)
	if steps == nil {
		t.Fatalf("the refusal didn't print both recovery commands:\n%s", out)
	}
	// The shell takes the quotes off, and this test starts Terraform without one.
	remove := strings.Fields(strings.Replace(steps[1], "'<address>'", address, 1))
	apply := append(strings.Fields(steps[2]), "-auto-approve")
	for _, step := range [][]string{remove, apply} {
		if out, err := c.command(step[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v failed: %v\n%s", step, err, out)
		}
	}
}

func (r *orderedRows) requireKept() {
	t := r.c.t
	t.Helper()
	r.requireDeletes(0)
	if got := r.liveUID(); got != r.uid {
		t.Fatalf("%s changed UID from %q to %q", r.api, r.uid, got)
	}
}

func (r *orderedRows) requireDeletes(want int) {
	r.c.t.Helper()
	if got := r.deletes(); got != want {
		r.c.t.Errorf("sent %d DELETEs to %s, want %d", got, r.api, want)
	}
}

func (r *orderedRows) deletes() int {
	var got int
	for _, request := range r.recorder.snapshot() {
		if request.method == http.MethodDelete && request.path == r.api {
			got++
		}
	}
	return got
}

func (r *orderedRows) requireNoLaterRowError(out string) {
	t := r.c.t
	t.Helper()
	if strings.Contains(out, laterRowError) {
		t.Errorf("the stopped replacement reported the new refusal:\n%s", out)
	}
}

func (r *orderedRows) destroys(mode string) {
	t, c := r.c.t, r.c
	t.Helper()
	var out string
	switch mode {
	case "plain":
		out = c.must("destroy", "-auto-approve")
	case "serial":
		out = c.must("destroy", "-auto-approve", serialRows)
	case "no-refresh":
		out = c.must("destroy", "-auto-approve", "-refresh=false")
	case "serial-no-refresh":
		out = c.must("destroy", "-auto-approve", "-refresh=false", serialRows)
	case "saved", "saved-no-refresh":
		args := []string{"plan", "-destroy", serialRows, "-out=x.tfplan"}
		if mode == "saved-no-refresh" {
			args = append(args, "-refresh=false")
		}
		r.requireNoLaterRowError(c.must(args...))
		out = c.must("apply", serialRows, "x.tfplan")
	default:
		t.Fatalf("unknown destroy mode %q", mode)
	}
	r.requireNoLaterRowError(out)
	// Both rows go. If they go side by side, each may send the delete.
	if got := r.deletes(); got != 1 && (mode != "plain" || got != 2) {
		t.Errorf("sent %d DELETEs to %s, want 1", got, r.api)
	}
	if status, _, err := readFake(r.api); status != http.StatusNotFound || err != nil {
		t.Fatalf("destroy left %s reading HTTP %d, %v", r.api, status, err)
	}
	requireNoManagedState(t, c)
}

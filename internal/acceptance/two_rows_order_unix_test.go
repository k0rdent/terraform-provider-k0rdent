//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const (
	serialRows      = "-parallelism=1"
	laterRowError   = "This plan would delete an object that this address keeps"
	olderRowWarning = "This plan can delete an object that another row keeps"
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

func TestAccTwoRows_AStoppedReplacementStillDestroys(t *testing.T) {
	fakeOnly(t, "it destroys an object held by a stopped replacement against the fake")
	t.Parallel()
	for _, mode := range []string{"serial", "serial-no-refresh", "saved"} {
		for _, tc := range orderedRowKinds("acc-row-split-" + mode) {
			if !testsOrderedDestroy(tc.resource) {
				continue
			}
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
	base += fmt.Sprintf(`
resource "terraform_data" "proof" {
  input = { id = %q, uid = %q, token = %q }
}
`, r.id, r.uid, "token-"+name)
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

func stopOrderedReplacement(t *testing.T, tc generatedCreateCase, name string) *orderedRows {
	t.Helper()
	r := newOrderedRows(t, tc)
	address := tc.resource + ".test"
	r.c.addEnv("TF_VAR_create_token", name)
	fields := waitForRowGate(tc.fields) + fmt.Sprintf("  id = %q\n  lifecycle {\n    create_before_destroy = true\n  }\n", name)
	base := tc.parent + orderedRowGate(name) + generatedCreateConfig(tc.resource, name, fields, true)
	r.c.write(formatHCL(base))
	r.c.must("apply", "-auto-approve", serialRows)
	r.recordObject(tc.collection, address)
	leaveSplitDeposed(t, r.c, base, address, "apply", serialRows)
	return r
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
	t := r.c.t
	t.Helper()
	var got int
	for _, request := range r.recorder.snapshot() {
		if request.method == http.MethodDelete && request.path == r.api {
			got++
		}
	}
	if got != want {
		t.Errorf("sent %d DELETEs to %s, want %d", got, r.api, want)
	}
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
	r.requireDeletes(1)
	if status, _, err := readFake(r.api); status != http.StatusNotFound || err != nil {
		t.Fatalf("destroy left %s reading HTTP %d, %v", r.api, status, err)
	}
	requireNoManagedState(t, c)
}

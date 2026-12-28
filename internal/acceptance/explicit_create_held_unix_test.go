//go:build unix

package acceptance

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	sdk "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// adoptingKind is a resource whose create token lets a create adopt an object
// that already has the configured ID.
type adoptingKind struct {
	name, resource, collection, fields string
	// claimReads is how often a takeover reads the object after its write.
	claimReads int32
}

func adoptingKinds() []adoptingKind {
	scope := generatedProjectPath + accProject
	return []adoptingKind{
		{"network", networkType, scope + "/networking/networks", generatedNetworkFabric + "  allow_replace = true\n", 3},
		{"security-group", securityGroupType, scope + "/networking/security-groups", "", 5},
		// A claim needs every pool and its live count.
		{"cluster", clusterType, clusterCollection, fmt.Sprintf("  cluster_type = %q\n  allow_replace = true\n"+
			"  node_pool = {\n    \"control-plane\" = { node_count = 1 }\n    %q = { node_count = 2 }\n  }\n", clusterTypeRef, accWorkerPool), 3},
	}
}

func (k adoptingKind) block(label, id, extra string) string {
	return fmt.Sprintf("resource %q %q {\n  id = %q\n  create_token = \"token-%s\"\n%s%s}\n", k.resource, label, id, id, extra, k.fields)
}

// object is the platform's answer for the ID, or "" once it's gone.
func (k adoptingKind) object(t *testing.T, id string) string {
	t.Helper()
	status, body, err := readFake(k.collection + "/" + id)
	if err != nil || status != http.StatusOK && status != http.StatusNotFound {
		t.Fatalf("reading %s: %d %v", id, status, err)
	}
	if status == http.StatusNotFound {
		return ""
	}
	var got struct {
		UID  string         `json:"uid"`
		Tags map[string]any `json:"tags"`
	}
	if err := json.Unmarshal(body, &got); err != nil || got.UID == "" {
		t.Fatalf("%s names no UID: %s %v", id, body, err)
	}
	return fmt.Sprint(got.UID, got.Tags)
}

func (k adoptingKind) addresses(c *cliRun) (held []string) {
	c.t.Helper()
	for _, address := range strings.Fields(c.must("state", "list")) {
		if strings.HasPrefix(address, k.resource+".") {
			held = append(held, address)
		}
	}
	return held
}

func eachAdoptingKind(t *testing.T, check func(*testing.T, adoptingKind)) {
	t.Helper()
	for _, k := range adoptingKinds() {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			check(t, k)
		})
	}
}

// requireOneObject checks that one address holds the object the platform has,
// and nothing is left to do.
func requireOneObject(t *testing.T, c *cliRun, k adoptingKind, id string) {
	t.Helper()
	if list := k.addresses(c); len(list) != 1 {
		t.Errorf("state holds %v, want one address", list)
	} else {
		c.holds(list[0], k.collection+"/"+id)
	}
	c.must("plan", "-detailed-exitcode")
}

// inAlias puts a resource under the second provider configuration, which runs
// as a process of its own.
const inAlias = "  provider = " + provider.ProviderTypeName + ".b\n"

// requireShared checks that a and b hold the object, and that it's as it was.
func requireShared(t *testing.T, c *cliRun, k adoptingKind, id, before string) {
	t.Helper()
	if after := k.object(t, id); after != before {
		t.Errorf("the second address changed the object from %s to %s", before, after)
	}
	uid := fakeUID(t, k.collection+"/"+id)
	for _, label := range []string{"a", "b"} {
		if held := c.heldUID(k.resource + "." + label); held != uid {
			t.Errorf("address %s holds UID %q, want %q", label, held, uid)
		}
	}
}

// deletesTheSharedObject removes address b while retaining a in the
// configuration. The two provider processes share a token but can't see each
// other's addresses. Deleting b removes the shared object. The next plan
// detects the loss and apply recreates the object.
func deletesTheSharedObject(t *testing.T, c *cliRun, k adoptingKind, id, a string) {
	t.Helper()
	object := k.collection + "/" + id
	writeAliased(c, a)
	sent := c.sendsOnly([]string{http.MethodDelete + " " + object}, object)
	c.must("apply", "-auto-approve")
	sent("the apply without the second address")
	if got := k.object(t, id); got != "" {
		t.Errorf("the platform still has %s, so this case can want what the others do", got)
	}
	c.step("the next plan", 2, "1 to add, 0 to change, 0 to destroy", "plan", "-detailed-exitcode")
	sent = c.sendsOnly([]string{http.MethodPost + " " + k.collection}, object)
	c.must("apply", "-auto-approve")
	sent("the apply after the loss")
	requireOneObject(t, c, k, id)
}

// refusesAnotherToken applies address b, whose provider configuration doesn't see
// a. The object has another token than b, so b mustn't take it over.
func refusesAnotherToken(c *cliRun, k adoptingKind, id string, order *claimDeleteOrder) {
	c.t.Helper()
	object := k.collection + "/" + id
	uid, before := c.holds(k.resource+".a", object), platformRow(c.t, object)
	order.take()
	out, code := c.runCode("apply", "-auto-approve")
	order.sentNothing("the apply with another token")
	if code != 1 {
		c.t.Errorf("the second address with another token exited %d, want a refusal:\n%s", code, out)
	}
	mustSay(c.t, "the refusal", out, "already exists", "was stopped before sending it",
		"its create token does not exactly match the `create_token` this configuration supplied, so it is not taken over", setBackToken)
	if after := platformRow(c.t, object); !reflect.DeepEqual(after, before) {
		c.t.Errorf("the refused address changed the object from %v to %v", before, after)
	}
	if rows, want := c.heldRows(), map[string][]heldRow{k.resource + ".a": {{uid: uid}}}; !maps.EqualFunc(rows, want, slices.Equal) {
		c.t.Errorf("state holds %+v after the refusal, want %+v", rows, want)
	}
}

// TestAccExplicitCreate_RefusesAnIDHeldAtAnotherAddress checks whether address
// b can adopt an object already held at a. If both addresses hold it, deleting
// b can destroy the object a still configures.
//
// In two cases, b's plan can't see a, so b adopts the object without writing.
// If the ID becomes known only during apply, the next plan rejects the
// duplicate rows. With separate provider configurations, later plans show no
// change. `terraform state rm` can remove one row while preserving the object.
// A different token still blocks adoption.
func TestAccExplicitCreate_RefusesAnIDHeldAtAnotherAddress(t *testing.T) {
	fakeOnly(t, "it reuses an ID held in state against the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		for _, mode := range []string{"apply", "saved-plan", "no-refresh", "alias", "alias-other-token", "unknown-id"} {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				checkHeldAtAnotherAddress(t, k, mode)
			})
		}
	})
}

func checkHeldAtAnotherAddress(t *testing.T, k adoptingKind, mode string) {
	t.Helper()
	c := newCLIRun(t)
	id := "acc-held-id-" + k.name + "-" + mode
	order := orderInFrontOf(t, c, k.collection+"/"+id)
	c.destroyOnCleanup() // It runs before the proxy closes.
	first := k.block("a", id, "")
	writeAliased(c, first)
	c.must("apply", "-auto-approve")
	before := k.object(t, id)

	second, destroy := k.block("b", id, ""), []string{"destroy", "-auto-approve", "-refresh=false"}
	args := []string{"apply", "-auto-approve"}
	switch mode {
	case "saved-plan":
		args = []string{"plan", "-out=held.tfplan"}
	case "no-refresh":
		args = append(args, "-refresh=false")
	case "alias":
		second, destroy = k.block("b", id, inAlias), destroy[:2]
	case "alias-other-token":
		second = strings.Replace(k.block("b", id, inAlias), `"token-`, `"other-token-`, 1)
	case "unknown-id":
		second = strings.Replace(second, fmt.Sprintf("%q", id), "terraform_data.id.output", 1) +
			fmt.Sprintf("resource \"terraform_data\" \"id\" {\n  input = %q\n}\n", id)
	}
	writeAliased(c, first, second)
	switch mode {
	case "alias":
		sent := c.sendsNothingTo(k.collection + "/" + id)
		c.must(args...)
		requireShared(t, c, k, id, before)
		c.must("plan", "-detailed-exitcode")
		sent("the second address")
		c.must("state", "rm", k.resource+".b")
	case "alias-other-token":
		refusesAnotherToken(c, k, id, order)
	case "unknown-id":
		sent := c.sendsNothingTo(k.collection + "/" + id)
		c.must(args...)
		sent("the second address")
		requireShared(t, c, k, id, before)
		out, code := c.runCode(args...)
		if code != 1 {
			t.Errorf("the next apply exited %d, want a refusal:\n%s", code, out)
		}
		mustSay(t, "the next apply", out, "Two rows in state hold one object", fmt.Sprintf("%q", id), "`terraform state rm`", "This plan was refused")
		requireShared(t, c, k, id, before)
	default:
		out, code := c.runCode(args...)
		if code != 1 {
			t.Errorf("the second address exited %d, want a refusal:\n%s", code, out)
		}
		mustSay(t, "the refusal", out, "Two addresses use the same ID", fmt.Sprintf("%q", id), "another address in this state", "Give each address its own `id`")
		if list := k.addresses(c); len(list) != 1 {
			t.Errorf("state holds %v, want address a alone", list)
		}
	}
	if after := k.object(t, id); after != before {
		t.Errorf("the second create changed the object from %s to %s", before, after)
	}

	writeAliased(c, first)
	c.must("apply", "-auto-approve")
	requireOneObject(t, c, k, id)
	if after := k.object(t, id); after != before {
		t.Errorf("letting go of the second address changed the object from %s to %s", before, after)
	}
	writeAliased(c, first, second)
	if mode == "alias" {
		c.must(args...)
		deletesTheSharedObject(t, c, k, id, first)
		writeAliased(c, first, second)
	}
	if mode == "unknown-id" {
		if deletesByTheOldCount(c, k, id, destroy) {
			writeAliased(c)
			return
		}
		destroy = []string{"destroy", "-auto-approve"}
	}
	deletes := countRequests(t, http.MethodDelete, k.collection+"/"+id)
	c.must(destroy...)
	deletes(1)
	if left := k.object(t, id); left != "" {
		t.Errorf("destroy left %s", left)
	}
	requireNoManagedState(t, c)
	writeAliased(c)
}

// deletesByTheOldCount runs destroy without refresh after removing b from state.
// The last refresh counted two rows, so the provider can't verify that a is now
// the only row. It must preserve the object and row and give recovery steps.
//
// Whether a's row still counts b depends on which of the two the last apply
// refreshed first. If it refreshed a first, a counts no other row. The delete
// then goes out, as it should: a is the only row left.
func deletesByTheOldCount(c *cliRun, k adoptingKind, id string, destroy []string) (deleted bool) {
	c.t.Helper()
	address, object := k.resource+".a", k.collection+"/"+id
	uid := c.holds(address, object)
	if list := k.addresses(c); len(list) != 1 {
		c.t.Fatalf("state holds %v, want address a alone", list)
	}
	if len(c.privateState(address)["leave_object"]) == 0 {
		sent := c.sendsOnly([]string{http.MethodDelete + " " + object}, object)
		c.must(destroy...)
		sent("the destroy of the only row")
		if left := k.object(c.t, id); left != "" {
			c.t.Errorf("the destroy of the only row left %s", left)
		}
		requireNoManagedState(c.t, c)
		return true
	}
	before := platformRow(c.t, object)
	sent := c.sendsNothingTo(object)
	out, code := c.runCode(destroy...)
	sent("the destroy without a new count")
	if code != 1 {
		c.t.Errorf("the destroy without a new count exited %d, want 1:\n%s", code, out)
	}
	mustSay(c.t, "the destroy without a new count", out, "Error: Another address may hold the", fmt.Sprintf("%q", id),
		"Nothing was deleted, and the row stays in state.", "Run the command again, without `-refresh=false`")
	if after := platformRow(c.t, object); !reflect.DeepEqual(after, before) {
		c.t.Errorf("the refused destroy changed the object from %v to %v", before, after)
	}
	c.requireRow(address, uid, "after the refused destroy")
	if list := k.addresses(c); len(list) != 1 {
		c.t.Errorf("state holds %v after the refused destroy, want address a alone", list)
	}
	return false
}

// TestAccExplicitCreate_SwapDuringATakeoverKeepsBothObjects swaps the IDs of
// two counted rows with create_before_destroy. The old copy's delete starts
// while the other row is still looking for the same object or taking it over. It
// mustn't delete the object. If it left the old copy in state, the next apply
// could refresh it before the row that has the object, and delete what the
// configuration keeps. With -parallelism=1 it does.
func TestAccExplicitCreate_SwapDuringATakeoverKeepsBothObjects(t *testing.T) {
	fakeOnly(t, "it orders requests in front of the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		// The apply of a saved plan reads the object once when it plans the create
		// again. The create's own search is the second read.
		for name, held := range map[string]struct {
			method string
			nth    int32
		}{"looking": {http.MethodGet, 2}, "taking": {http.MethodPatch, 1}} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				swapsDuringATakeover(t, k, name, held.method, held.nth)
			})
		}
	})
}

// swapsDuringATakeover holds the nth request of this method for x until the
// delete of the old copy of x has begun.
func swapsDuringATakeover(t *testing.T, k adoptingKind, name, method string, nth int32) {
	t.Helper()
	c := newCLIRun(t)
	x, y := "acc-swap-"+name+"-"+k.name+"-x", "acc-swap-"+name+"-"+k.name+"-y"
	order := orderInFrontOf(t, c, k.collection+"/"+x)
	c.destroyOnCleanup() // It runs before the proxy closes.
	body := func(display string, ids ...string) string {
		return fmt.Sprintf("locals {\n  ids = [%q, %q]\n}\nresource %q \"test\" {\n  count = 2\n  id = local.ids[count.index]\n"+
			"  display_name = %q\n  create_token = \"token-${local.ids[count.index]}\"\n%s  lifecycle {\n    create_before_destroy = true\n  }\n}\n",
			ids[0], ids[1], k.resource, display, k.fields)
	}
	writeAliased(c, body("before", x, y))
	c.must("apply", "-auto-approve")
	uids := map[string]string{x: fakeUID(t, k.collection+"/"+x), y: fakeUID(t, k.collection+"/"+y)}
	order.take()

	writeAliased(c, body("after", y, x))
	c.must("plan", "-out=swap.tfplan")
	var seen atomic.Int32
	out, code := order.apply(c, orderGates{deleteWaits: true, claims: func(r *http.Request) bool {
		return r.Method == method && r.URL.Path == order.object && seen.Add(1) == nth
	}}, k.resource+".test[0]", k.resource+".test[1]", "swap.tfplan")
	if code != 0 {
		t.Errorf("the swap exited %d:\n%s", code, out)
	}
	c.must("apply", "-auto-approve", "-parallelism=1")
	for _, write := range order.take() {
		if !strings.HasPrefix(write, http.MethodPatch+" ") {
			t.Errorf("the swap sent %q, want no delete and no create", write)
		}
	}
	for id, uid := range uids {
		if k.object(t, id) == "" {
			t.Errorf("the swap deleted %s", id)
		} else if live := fakeUID(t, k.collection+"/"+id); live != uid {
			t.Errorf("%s went from uid %s to %s", id, uid, live)
		}
	}
	c.must("plan", "-detailed-exitcode")
}

// TestAccExplicitCreate_RefusesOneIDAtTwoNewAddresses checks two new addresses
// with the same ID. A single provider configuration rejects the duplicate
// during planning. Separate configurations can't detect the conflict. If the
// requests run in sequence, the second address adopts the object by token
// without writing. Either row can then leave state without deleting the object.
// If both lookups precede creation, the platform rejects one create.
func TestAccExplicitCreate_RefusesOneIDAtTwoNewAddresses(t *testing.T) {
	fakeOnly(t, "it creates two addresses with one ID against the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		t.Run("alias=false", func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			c.destroyOnCleanup()
			id := "acc-pair-id-" + k.name + "-false"
			writeAliased(c, k.block("a", id, ""), k.block("b", id, ""))
			out, code := c.runCode("apply", "-auto-approve")
			if code != 1 {
				t.Errorf("creating both exited %d, want a refusal:\n%s", code, out)
			}
			mustSay(t, "the refusal", out, "Two addresses use the same ID", fmt.Sprintf("%q", id))
			if got := k.object(t, id); got != "" {
				t.Errorf("the refused plan created %s", got)
			}
			writeAliased(c)
		})
		t.Run("alias=true", func(t *testing.T) {
			t.Parallel()
			sharesANewObject(t, k, "acc-pair-id-"+k.name+"-true", "", 1)
		})
		t.Run("alias=true-in-turn", func(t *testing.T) {
			t.Parallel()
			sharesANewObject(t, k, "acc-pair-id-"+k.name+"-turn", "  depends_on = ["+k.resource+".a]\n", 0)
		})
	})
}

// sharesANewObject creates one object at two addresses in two provider
// configurations. The platform may refuse this many creates, because the name was
// just taken. extra goes into address b.
func sharesANewObject(t *testing.T, k adoptingKind, id, extra string, refused int) {
	t.Helper()
	c := newCLIRun(t)
	recorder := newPipelineRecorder(t, endpoint)
	c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
	c.destroyOnCleanup() // It runs before the recorder closes.
	writeAliased(c, k.block("a", id, ""), k.block("b", id, inAlias+extra))
	c.must("apply", "-auto-approve")
	before := k.object(t, id)
	requireShared(t, c, k, id, before)
	c.must("plan", "-detailed-exitcode")
	var answers []int
	for _, sent := range recorder.snapshot() {
		if !writesTo(sent.method, sent.path, k.collection+"/"+id) {
			continue
		}
		if sent.method != http.MethodPost || sent.path != k.collection {
			t.Errorf("creating both addresses sent %v, want creates alone", sent)
		}
		answers = append(answers, sent.status)
	}
	slices.Sort(answers)
	if !slices.Equal(answers, []int{http.StatusCreated}) && (refused == 0 || !slices.Equal(answers, []int{http.StatusCreated, http.StatusConflict})) {
		t.Errorf("the creates of both addresses were answered %v, want one made and at most %d refused", answers, refused)
	}

	c.must("state", "rm", k.resource+".a")
	writeAliased(c, k.block("b", id, inAlias))
	c.must("apply", "-auto-approve")
	requireOneObject(t, c, k, id)
	if after := k.object(t, id); after != before {
		t.Errorf("letting go of one address changed the object from %s to %s", before, after)
	}
}

// Terraform doesn't order a rename's delete and its create, so each runs a
// few times. Both are in one provider configuration. The object keeps its UID, or
// its delete was sent before the claim began, and the next apply finishes it. See
// TestAccExplicitCreate_RenameAcrossProvidersEndsWithOneObject for two.
func TestAccExplicitCreate_AllowsARename(t *testing.T) {
	fakeOnly(t, "it renames addresses against the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		for _, mode := range []string{"apply", "saved-plan"} {
			for i := range 4 {
				t.Run(fmt.Sprintf("%s/%d", mode, i), func(t *testing.T) {
					t.Parallel()
					c := newCLIRun(t)
					r := startRename(t, c, k, fmt.Sprintf("acc-rename-id-%s-%s-%d", k.name, mode, i), "")
					writeAliased(c, k.block("b", r.id, ""))
					how := "-auto-approve"
					if mode == "saved-plan" {
						how = "rename.tfplan"
						c.must("plan", "-out="+how)
					}
					r.apply(t, orderGates{}, how).inEitherOrder(t, nil)
				})
			}
		}
	})
}

// One address leaves out the ID its token derives and the other sets it. The
// plan knows the derived ID, so it refuses both, whether a is in state or not.
func TestAccExplicitCreate_RefusesAnIDItsTokenDerives(t *testing.T) {
	fakeOnly(t, "it reuses a derived ID against the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		if k.name == "cluster" {
			return // A cluster's ID is always configured.
		}
		c := newCLIRun(t)
		c.destroyOnCleanup()
		token := "held-derived-" + k.name
		body := func(label, id string) string {
			return fmt.Sprintf("resource %q %q {\n%s  create_token = %q\n%s}\n", k.resource, label, id, token, k.fields)
		}
		a, b := body("a", ""), body("b", fmt.Sprintf("  id = %s.a.id\n", k.resource))
		writeAliased(c, a, b)
		out, code := c.runCode("apply", "-auto-approve")
		if code != 1 {
			t.Fatalf("one object at two new addresses exited %d, want a refusal:\n%s", code, out)
		}
		id := k.derivedID(token)
		mustSay(t, "apply", out, "Two addresses use the same ID", id, "its own `id` and `create_token`")
		requireNoManagedState(t, c)
		if made := k.object(t, id); made != "" {
			t.Fatalf("the refused plan created %s", made)
		}
		writeAliased(c, a)
		c.must("apply", "-auto-approve")
		c.must("plan", "-detailed-exitcode")
		before := k.object(t, id)
		writeAliased(c, a, b)
		out, code = c.runCode("apply", "-auto-approve")
		if held := k.addresses(c); code != 1 || len(held) != 1 {
			t.Fatalf("one object at two addresses exited %d, state %v:\n%s", code, held, out)
		}
		mustSay(t, "apply beside the first address", out, "Two addresses use the same ID", id)
		if after := k.object(t, id); after != before || before == "" {
			t.Errorf("the refused address changed the object from %s to %s", before, after)
		}
		writeAliased(c, a)
		c.must("plan", "-detailed-exitcode")
		t.Run("created again", func(t *testing.T) { derivedIDIsFreeAfterDestroy(t, k) })
	})
}

// derivedID is the ID that the provider derives from a token.
func (k adoptingKind) derivedID(token string) string {
	kind := sdk.KindNetwork
	if k.name == "security-group" {
		kind = sdk.KindSecurityGroup
	}
	return sdk.DeriveCreateID(accProject, accRegion, kind, token)
}

// derivedIDIsFreeAfterDestroy creates, destroys, and recreates an object with
// the same token-derived ID in one working directory.
func derivedIDIsFreeAfterDestroy(t *testing.T, k adoptingKind) {
	c := newCLIRun(t)
	token := "held-again-" + k.name
	id := k.derivedID(token)
	t.Cleanup(func() { removeGeneratedCreateFixture(t, k.collection+"/"+id) })
	c.write(formatHCL(fmt.Sprintf("resource %q \"test\" {\n  id = %q\n  create_token = %q\n%s}\n", k.resource, id, token, k.fields)))
	for _, name := range []string{"first", "second"} {
		writeFile(t, filepath.Join(c.dir, name+".tftest.hcl"), fmt.Sprintf("run %q {\n  command = apply\n}\n", name))
	}
	if out, ok := c.run("test", "-no-color"); !ok {
		t.Errorf("the second create of the ID was refused:\n%s", out)
	}
}

// The first element leaves a counted list, so index 0 takes the ID that
// index 1 gives up, in either order. A reversed list swaps the two.
func TestAccExplicitCreate_AllowsShiftedLists(t *testing.T) {
	fakeOnly(t, "it shifts counted lists against the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		for _, change := range []string{"shift", "swap"} {
			for _, before := range []bool{false, true} {
				for i := range 4 {
					t.Run(fmt.Sprintf("%s/cbd=%t/%d", change, before, i), func(t *testing.T) {
						t.Parallel()
						c := newCLIRun(t)
						c.destroyOnCleanup()
						x := fmt.Sprintf("acc-%s-id-%s-%t-%d-x", change, k.name, before, i)
						y := strings.TrimSuffix(x, "x") + "y"
						body := func(ids ...string) string {
							return fmt.Sprintf("locals {\n  ids = [%s]\n}\nresource %q \"test\" {\n  count = length(local.ids)\n  id = local.ids[count.index]\n"+
								"  create_token = \"token-${local.ids[count.index]}\"\n%s  lifecycle {\n    create_before_destroy = %t\n  }\n}\n",
								`"`+strings.Join(ids, `", "`)+`"`, k.resource, k.fields, before)
						}
						writeAliased(c, body(x, y))
						c.must("apply", "-auto-approve")
						want := 2
						if change == "swap" {
							writeAliased(c, body(y, x))
						} else {
							writeAliased(c, body(y))
							want = 1
						}
						// As in a rename, one address can find the object that the
						// other is deleting. The next apply settles it.
						if out, ok := c.run("apply", "-auto-approve"); !ok {
							if strings.Contains(out, "Two addresses use the same ID") {
								t.Fatalf("the %s was refused as a second address:\n%s", change, out)
							}
							c.must("apply", "-auto-approve")
						}
						c.must("plan", "-detailed-exitcode")
						if list := strings.Fields(c.must("state", "list")); len(list) != want {
							t.Errorf("state holds %v, want %d addresses", list, want)
						}
						if k.object(t, y) == "" || (k.object(t, x) == "") != (want == 1) {
							t.Errorf("the %s left x %q and y %q", change, k.object(t, x), k.object(t, y))
						}
					})
				}
			}
		}
	})
}

// Changes that leave each object at one address go through.
func TestAccExplicitCreate_AllowsOneAddressPerObject(t *testing.T) {
	fakeOnly(t, "it moves, replaces and claims objects against the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		a, b := k.resource+".a", k.resource+".b"
		for _, tc := range []struct {
			name   string
			before func(c *cliRun, id string)
			after  func(id string) string
			args   []string
		}{
			{name: "replaced", args: []string{"-replace=" + a}},
			{name: "replaced-without-refresh", args: []string{"-replace=" + a, "-refresh=false"}},
			{name: "tainted", before: func(c *cliRun, _ string) { c.must("taint", a) }},
			{name: "claimed", before: func(c *cliRun, _ string) { c.must("state", "rm", a) }},
			{name: "claimed-at-a-new-address", before: func(c *cliRun, _ string) { c.must("state", "rm", a) },
				after: func(id string) string { return k.block("b", id, "") }},
			{name: "forgotten", after: func(id string) string {
				return fmt.Sprintf("removed {\n  from = %s\n  lifecycle {\n    destroy = false\n  }\n}\n", a) + k.block("b", id, "")
			}},
			{name: "imported", before: func(c *cliRun, _ string) { c.must("state", "rm", a) },
				after: func(id string) string {
					return fmt.Sprintf("import {\n  to = %s\n  id = \"%s/%s/%s\"\n}\n", b, accRegion, accProject, id) + k.block("b", id, "")
				}},
			{name: "moved", after: func(id string) string {
				return fmt.Sprintf("moved {\n  from = %s\n  to = %s\n}\n", a, b) + k.block("b", id, "")
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				c := newCLIRun(t)
				c.destroyOnCleanup()
				id := "acc-one-id-" + k.name + "-" + tc.name
				writeAliased(c, k.block("a", id, ""))
				c.must("apply", "-auto-approve")
				if tc.before != nil {
					tc.before(c, id)
				}
				if tc.after != nil {
					writeAliased(c, tc.after(id))
				}
				c.must(append([]string{"apply", "-auto-approve"}, tc.args...)...)
				requireOneObject(t, c, k, id)
			})
		}
	})
}

// moved carries counted objects to for_each keys while a new key is added.
func TestAccExplicitCreate_AllowsCountToForEach(t *testing.T) {
	fakeOnly(t, "it moves counted objects against the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		c := newCLIRun(t)
		c.destroyOnCleanup()
		id := "acc-each-id-" + k.name + "-"
		body := func(meta, key string) string {
			return strings.Replace(k.block("a", id+"${"+key+"}", ""), "{\n", "{\n  "+meta+"\n", 1)
		}
		writeAliased(c, body("count = 2", "count.index"))
		c.must("apply", "-auto-approve")
		moved := ""
		for i := range 2 {
			moved += fmt.Sprintf("moved {\n  from = %[1]s.a[%[2]d]\n  to = %[1]s.a[\"%[2]d\"]\n}\n", k.resource, i)
		}
		writeAliased(c, moved, body(`for_each = toset(["0", "1", "2"])`, "each.key"))
		out := c.must("apply", "-auto-approve")
		mustSay(t, "the move", out, "1 added, 0 changed, 0 destroyed")
		c.must("plan", "-detailed-exitcode")
	})
}

// The same ID names different objects in another project or resource type.
func TestAccExplicitCreate_AllowsOneIDInOtherScopesAndTypes(t *testing.T) {
	fakeOnly(t, "it reuses an ID in two projects against the fake")
	t.Parallel()
	c := newCLIRun(t)
	c.destroyOnCleanup()
	const id = "acc-shared-id"
	var first, second []string
	for _, k := range adoptingKinds() {
		first = append(first, k.block("a", id, ""))
		second = append(second, k.block("b", id, "  project = \"example\"\n"))
	}
	writeAliased(c, first[0])
	c.must("apply", "-auto-approve")
	all := append(first, second...)
	writeAliased(c, all...)
	c.must("apply", "-auto-approve")
	c.must("plan", "-detailed-exitcode")
	if list := strings.Fields(c.must("state", "list")); len(list) != len(all) {
		t.Errorf("state holds %v, want %d addresses", list, len(all))
	}
}

//go:build unix

package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// claimDeleteOrder is a proxy in front of a rename's provider, from its first
// apply to its last. It records every write that was sent, whatever the answer.
// With gates, it also orders the claim at the new address against the delete at
// the old one.
type claimDeleteOrder struct {
	t        *testing.T
	object   string
	upstream *url.URL

	mu    sync.Mutex
	gates orderGates
	sent  []*sentWrite
}

// sentWrite is a write and the status that the platform answered it with.
type sentWrite struct {
	what   string
	status int
}

// orderGates are the points where one address waits for the other. A gate that
// never opens fails the test.
type orderGates struct {
	// claims identifies a request that shows the claim is in progress. On the first
	// match, the proxy creates claim-started so the old address can start its
	// delete. The proxy holds the request until the delete finishes or the wait
	// expires.
	claims func(*http.Request) bool
	// deleteWaits holds the claim only until the delete has begun and had time to
	// fail or to send its request. The delete mustn't end before the claim.
	deleteWaits bool
	// deleteFirst writes the file delete-started when the DELETE comes, and holds
	// the DELETE until the claim has ended. The new address waits for the file.
	deleteFirst bool
	// goneFirst writes the file delete-started once the DELETE has removed the
	// object.
	goneFirst bool

	dir                                string
	deleteBegan, deleteEnded, claimEnd <-chan struct{}
}

const (
	claimStarted  = "claim-started"
	deleteStarted = "delete-started"
	gateLimit     = 20 * time.Second
	// waitsAtLeast is how long a delete has to wait for a held claim.
	waitsAtLeast = 500 * time.Millisecond
)

// orderInFrontOf puts the proxy in front of every later command of this run.
func orderInFrontOf(t *testing.T, c *cliRun, object string) *claimDeleteOrder {
	t.Helper()
	upstream, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	order := &claimDeleteOrder{t: t, object: object, upstream: upstream}
	server := httptest.NewServer(order)
	t.Cleanup(server.Close)
	c.addEnv(provider.EnvVar("ENDPOINT"), server.URL)
	return order
}

func (o *claimDeleteOrder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	gates, write, opens := o.arrives(r)
	if opens && gates.claims != nil {
		o.tell(gates.dir, claimStarted)
		if gates.deleteWaits {
			o.await(gates.deleteBegan, "the delete at the old address never began")
			select {
			case <-gates.deleteEnded:
				o.t.Error("the delete at the old address didn't wait for the claim")
			case <-time.After(waitsAtLeast):
			}
		} else {
			o.await(gates.deleteEnded, "the delete at the old address never ended")
		}
	}
	if opens && gates.deleteFirst {
		o.tell(gates.dir, deleteStarted)
		o.await(gates.claimEnd, "the claim at the new address never ended")
	}
	o.forward(w, r, write)
	if opens && gates.goneFirst {
		if !testwait.Within(context.WithoutCancel(r.Context()), gateLimit, 20*time.Millisecond, func(context.Context) bool {
			status, _, err := readFake(o.object)
			return err == nil && status == http.StatusNotFound
		}) {
			o.t.Error("the delete at the old address never removed the object")
		}
		o.tell(gates.dir, deleteStarted)
	}
}

// forward sends the request on, and records the answer to a write.
func (o *claimDeleteOrder) forward(w http.ResponseWriter, r *http.Request, write *sentWrite) {
	proxy := httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(o.upstream) },
		ModifyResponse: func(answer *http.Response) error {
			if write != nil {
				o.mu.Lock()
				defer o.mu.Unlock()
				write.status = answer.StatusCode
			}
			return nil
		},
	}
	proxy.ServeHTTP(w, r)
}

// arrives records the request if it's a write. It returns the gates, that write,
// and whether this request is the one that opens the gates.
func (o *claimDeleteOrder) arrives(r *http.Request) (gates orderGates, write *sentWrite, opens bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if r.Method != http.MethodGet && r.Method != http.MethodHead && !strings.HasSuffix(r.URL.Path, "/auth/token") {
		write = &sentWrite{what: r.Method + " " + r.URL.Path}
		o.sent = append(o.sent, write)
	}
	gates = o.gates
	if gates.claims != nil {
		opens = gates.claims(r)
	} else {
		opens = r.Method == http.MethodDelete && r.URL.Path == o.object
	}
	if opens {
		o.gates = orderGates{}
	}
	return gates, write, opens
}

// arrange sets the gates. It reports whether earlier ones never opened.
func (o *claimDeleteOrder) arrange(gates orderGates) (unopened bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	unopened = o.gates.claims != nil || o.gates.deleteFirst || o.gates.goneFirst
	o.gates = gates
	return unopened
}

// take returns writes sent since the previous call. It includes the status of
// each unsuccessful write so the test can't mistake it for an expected success.
func (o *claimDeleteOrder) take() (sent []string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, write := range o.sent {
		what := write.what
		if write.status < 200 || write.status > 299 {
			what += fmt.Sprintf(" answered %d", write.status)
		}
		sent = append(sent, what)
	}
	o.sent = nil
	return sent
}

// sentNothing checks that no write was sent since the last look.
func (o *claimDeleteOrder) sentNothing(step string) {
	o.t.Helper()
	if sent := o.take(); len(sent) != 0 {
		o.t.Errorf("%s sent %q, want nothing", step, sent)
	}
}

// tell writes the file that the other address waits for.
func (o *claimDeleteOrder) tell(dir, file string) {
	if err := os.WriteFile(filepath.Join(dir, file), nil, 0o600); err != nil {
		o.t.Errorf("telling the other address to go on: %v", err)
	}
}

func (o *claimDeleteOrder) await(ended <-chan struct{}, otherwise string) {
	select {
	case <-ended:
	case <-time.After(gateLimit):
		o.t.Error(otherwise)
	}
}

// applyStream reads the messages of `apply -json` while it runs.
type applyStream struct {
	line []byte
	text strings.Builder
	// began and ended track one channel per change, as an address and an action.
	// Each closes when that change starts, or finishes in success or failure.
	began, ended map[string]chan struct{}
}

func (s *applyStream) Write(p []byte) (int, error) {
	s.line = append(s.line, p...)
	for {
		line, rest, found := bytes.Cut(s.line, []byte("\n"))
		if !found {
			return len(p), nil
		}
		s.read(line)
		s.line = rest
	}
}

func (s *applyStream) read(line []byte) {
	var m struct {
		Message    string `json:"@message"`
		Type       string
		Diagnostic struct{ Detail string }
		Hook       struct {
			Resource struct{ Addr string }
			Action   string
		}
	}
	if json.Unmarshal(line, &m) != nil {
		m.Message = string(line)
	}
	s.text.WriteString(m.Message + "\n" + m.Diagnostic.Detail + "\n")
	switch change := m.Hook.Resource.Addr + " " + m.Hook.Action; m.Type {
	case "apply_start":
		closeOnce(s.began, change)
	case "apply_complete", "apply_errored":
		closeOnce(s.ended, change)
	}
}

func closeOnce(all map[string]chan struct{}, change string) {
	if c := all[change]; c != nil {
		close(c)
		delete(all, change)
	}
}

// renamedField makes the new address differ from the object, so that its
// takeover has to send a PATCH before it's finished.
const renamedField = "  display_name = \"renamed\"\n"

// deletedElsewhere is what the new address says while the old one is deleting.
const deletedElsewhere = "this run also deletes it for another address. No state was recorded"

// oldAddressWaits makes the delete at address a wait for the file claim-started.
// Its own destroy comes first, and fails if the file never comes.
func oldAddressWaits(k adoptingKind, count int) string {
	after := ""
	if count == 1 {
		after = fmt.Sprintf("  depends_on = [%s.a]\n", k.resource)
	}
	return fmt.Sprintf(`resource "terraform_data" "last" {
  count = %d
%s  provisioner "local-exec" {
    when    = destroy
    command = "%s"
  }
}
`, count, after, untilFile(claimStarted))
}

// saysClaimed writes the file claim-started once address b has its row.
func saysClaimed(k adoptingKind) string {
	return fmt.Sprintf(`resource "terraform_data" "claimed" {
  depends_on = [%s.b]
  provisioner "local-exec" {
    command = "touch %s"
  }
}
`, k.resource, claimStarted)
}

// afterTheDelete makes a resource wait for newAddressWaits.
const afterTheDelete = "  depends_on = [terraform_data.deleted]\n"

// newAddressWaits is a block that waits for the file delete-started.
func newAddressWaits() string {
	return fmt.Sprintf(`resource "terraform_data" "deleted" {
  provisioner "local-exec" {
    command = "%s"
  }
}
`, untilFile(deleteStarted))
}

func untilFile(name string) string {
	return "i=0; until [ -e " + name + " ]; do sleep 0.1; i=$((i+1)); [ $i -lt 200 ] || exit 1; done"
}

// rename is one object whose resource moves from address a to address b, without
// a `moved` block.
type rename struct {
	c       *cliRun
	k       adoptingKind
	id      string
	order   *claimDeleteOrder
	created string               // What the first apply said.
	uid     string               // The object's UID before the rename.
	beside  map[string][]heldRow // The rows of other objects, which have to stay.
}

func (r rename) object() string  { return r.k.collection + "/" + r.id }
func (r rename) deletes() string { return http.MethodDelete + " " + r.object() }
func (r rename) creates() string { return http.MethodPost + " " + r.k.collection }

// claims are the writes of a claim with this edit.
func (r rename) claims(edit string) []string {
	if edit == "" {
		return nil // It found nothing to change.
	}
	return []string{http.MethodPatch + " " + r.object()}
}

// patches says whether a request is the write of a claim.
func (r rename) patches(req *http.Request) bool {
	return req.Method == http.MethodPatch && req.URL.Path == r.object()
}

// startRename makes the object at address a. blocks go beside it.
func startRename(t *testing.T, c *cliRun, k adoptingKind, id, extra string, blocks ...string) rename {
	t.Helper()
	r := rename{c: c, k: k, id: id}
	r.order = orderInFrontOf(t, c, r.object())
	c.destroyOnCleanup() // It runs before the proxy closes.
	writeAliased(c, append([]string{k.block("a", id, extra)}, blocks...)...)
	r.created = c.must("apply", "-auto-approve")
	r.uid = c.holds(k.resource+".a", r.object())
	r.beside = c.heldRows()
	delete(r.beside, k.resource+".a")
	r.order.take()
	return r
}

// renameEnd is how a rename ended.
type renameEnd struct {
	rename
	out  string
	code int
	rows map[string][]heldRow
	live string   // The UID on the platform, or "" once the object is gone.
	sent []string // Every write since the first apply, in order.
}

// apply runs the rename in the order of these gates.
func (r rename) apply(t *testing.T, gates orderGates, args ...string) renameEnd {
	t.Helper()
	out, code := r.order.apply(r.c, gates, r.k.resource+".a", r.k.resource+".b", args...)
	end := renameEnd{rename: r, out: out, code: code, rows: r.c.heldRows(), sent: r.order.take()}
	if r.k.object(t, r.id) != "" {
		end.live = fakeUID(t, r.object())
	}
	return end
}

// apply runs an apply that deletes the object's row at one address and claims
// the object at another, in the order of these gates.
func (o *claimDeleteOrder) apply(c *cliRun, gates orderGates, deletes, claims string, args ...string) (out string, code int) {
	o.t.Helper()
	began, ended, claimed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	stream := &applyStream{
		began: map[string]chan struct{}{deletes + " delete": began},
		ended: map[string]chan struct{}{deletes + " delete": ended, claims + " create": claimed},
	}
	gates.dir, gates.deleteBegan, gates.deleteEnded, gates.claimEnd = c.dir, began, ended, claimed
	o.arrange(gates)
	cmd := c.command(append([]string{"apply", "-json"}, args...)...)
	cmd.Stdout, cmd.Stderr = stream, stream
	err := cmd.Run()
	if o.arrange(orderGates{}) {
		o.t.Error("the request that the gate waits for never came")
	}
	var exited *exec.ExitError
	if err != nil && !errors.As(err, &exited) {
		o.t.Fatal(err)
	}
	return stream.text.String(), cmd.ProcessState.ExitCode()
}

// wantedEnd records the expected exit code, state rows at both addresses,
// platform UID, writes, and diagnostic text for a rename.
type wantedEnd struct {
	code       int
	a, b       []heldRow
	live       string
	sent, says []string
}

func (e renameEnd) ended(t *testing.T, want wantedEnd) {
	t.Helper()
	rows := e.rowsWith(want.a, want.b)
	if e.code != want.code || !maps.EqualFunc(e.rows, rows, slices.Equal) || e.live != want.live || !slices.Equal(e.sent, want.sent) {
		t.Errorf("the rename of uid %s exited %d with %+v in state, %q on the platform and the writes %q, want %d, %+v, %q and %q:\n%s",
			e.uid, e.code, e.rows, e.live, e.sent, want.code, rows, want.live, want.sent, e.out)
	}
	mustSay(t, "the rename", e.out, want.says...)
}

// rowsWith is the whole state with these rows at the two addresses.
func (r rename) rowsWith(a, b []heldRow) map[string][]heldRow {
	rows := map[string][]heldRow{}
	maps.Copy(rows, r.beside)
	for label, held := range map[string][]heldRow{"a": a, "b": b} {
		if len(held) != 0 {
			rows[r.k.resource+"."+label] = held
		}
	}
	return rows
}

// claimWasFinished returns the expected result of a delete after a successful
// claim. Address b owns the object, and the old address drops its row without
// sending a delete.
func (r rename) claimWasFinished(claims []string) wantedEnd {
	return wantedEnd{b: []heldRow{{uid: r.uid}}, live: r.uid, sent: claims, says: []string{"The replacement adopted the same"}}
}

// claimWasUnderWay returns the expected result of a delete that ran out of time
// during a claim. Ownership at b is still uncertain, so it fails without sending a
// DELETE request. Both rows remain in state.
func (r rename) claimWasUnderWay(claims []string) wantedEnd {
	return wantedEnd{code: 1, a: []heldRow{{uid: r.uid}}, b: []heldRow{{uid: r.uid}}, live: r.uid, sent: claims, says: []string{
		"is moving to another address", "Nothing was deleted, and the row stays in state", "Apply again.", "add a `moved` block first",
	}}
}

// deleteWasUnderWay returns the expected refusal of a claim while deletion is
// in progress.
func (r rename) deleteWasUnderWay() wantedEnd {
	return wantedEnd{code: 1, sent: []string{r.deletes()}, says: []string{deletedElsewhere, "Apply again."}}
}

// claimWasRefused returns the expected result when a claim saves no row.
// Deletion was in progress or the object was gone on the second read.
func (e renameEnd) claimWasRefused() wantedEnd {
	want := e.deleteWasUnderWay()
	if !strings.Contains(e.out, deletedElsewhere) {
		want.says = e.goneAtTheClaim()
	}
	return want
}

// goneAtTheClaim is what the new address says once the object it found is gone.
func (r rename) goneAtTheClaim() []string {
	if r.k.resource == clusterType {
		return []string{"Error: Could not confirm the cluster's identity", "Nothing was written. Plan again."}
	}
	return []string{"Error: The claimed " + strings.ReplaceAll(r.k.name, "-", " ") + " did not finish provisioning",
		"the object no longer matches the claimed ID, UID and create proof"}
}

// deleteWasFinished is a create that came after the delete, and made a new object.
func (e renameEnd) deleteWasFinished(t *testing.T) wantedEnd {
	t.Helper()
	if e.live == e.uid || e.live == "" {
		t.Errorf("the platform has uid %q after the rename, want a new object in place of %s", e.live, e.uid)
	}
	return wantedEnd{b: []heldRow{{uid: e.live}}, live: e.live, sent: []string{e.deletes(), e.creates()}}
}

// inEitherOrder tests a rename without forcing either request to go first. The
// object must retain its UID unless the provider sent DELETE before the claim
// began. The next apply must complete the rename.
func (e renameEnd) inEitherOrder(t *testing.T, claims []string) {
	t.Helper()
	b := e.rows[e.k.resource+".b"]
	switch {
	case len(b) == 0:
		e.ended(t, e.claimWasRefused())
		e.recovers(t, e.creates())
	case b[0].uid == e.uid:
		e.ended(t, e.claimWasFinished(claims))
		e.recovers(t)
	default:
		e.ended(t, e.deleteWasFinished(t))
		e.recovers(t)
	}
	e.settled(t)
}

// recovers runs the next apply and checks the exact writes. State must retain
// the unrelated rows and contain one row for the renamed object. That row must
// refer to the original object unless this apply created a new one.
func (e renameEnd) recovers(t *testing.T, sent ...string) {
	t.Helper()
	out := e.c.must("apply", "-auto-approve")
	if got := e.order.take(); !slices.Equal(got, sent) {
		t.Errorf("the next apply sent %q, want %q:\n%s", got, sent, out)
	}
	live := fakeUID(t, e.object())
	if made := slices.Contains(sent, e.creates()); made != (live != e.live) || made && live == e.uid {
		t.Errorf("the next apply left uid %s, after %q and %s before it, want a new one: %t", live, e.live, e.uid, made)
	}
	if rows, want := e.c.heldRows(), e.rowsWith(nil, []heldRow{{uid: live}}); !maps.EqualFunc(rows, want, slices.Equal) {
		t.Errorf("the next apply left %+v in state, want %+v:\n%s", rows, want, out)
	}
}

// settled checks that nothing is left to do.
func (e renameEnd) settled(t *testing.T) {
	t.Helper()
	e.c.must("plan", "-detailed-exitcode")
	e.order.sentNothing("the last plan")
}

// A rename without a `moved` block deletes at the old address and claims at the
// new one, in either order. Once the claim has begun, the old address mustn't
// delete the object. The tests below force each order.
func TestAccExplicitCreate_RenameNeverDeletesAClaimedObject(t *testing.T) {
	fakeOnly(t, "it records the requests in front of the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		for _, mode := range []string{"one-provider", "no-shared-store"} {
			for suffix, edit := range map[string]string{"": "", "-edited": renamedField} {
				t.Run(mode+suffix, func(t *testing.T) {
					t.Parallel()
					c := newCLIRun(t)
					if mode == "no-shared-store" {
						// Exercise the rename in a group-writable working directory.
						if err := os.Chmod(c.dir, 0o775); err != nil {
							t.Fatal(err)
						}
					}
					r := startRename(t, c, k, "acc-order-id-"+k.name+"-"+mode+suffix, "")
					writeAliased(c, k.block("b", r.id, edit))
					r.apply(t, orderGates{}, "-auto-approve").inEitherOrder(t, r.claims(edit))
				})
			}
		}
	})
}

// TestAccExplicitCreate_RenameAfterTheClaimKeepsTheObject checks the delete
// timings. If the delete starts before the claim's PATCH returns, it waits and
// then drops the old row without deleting the object, as it does once the claim
// is complete. If its own timeout ends first, it fails and the next apply
// finishes the rename.
func TestAccExplicitCreate_RenameAfterTheClaimKeepsTheObject(t *testing.T) {
	fakeOnly(t, "it orders requests in front of the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		t.Run("under-way", func(t *testing.T) {
			t.Parallel()
			r := startRename(t, newCLIRun(t), k, "acc-order-claim-first-"+k.name, "", oldAddressWaits(k, 1))
			writeAliased(r.c, k.block("b", r.id, renamedField), oldAddressWaits(k, 0))
			end := r.apply(t, orderGates{claims: r.patches, deleteWaits: true}, "-auto-approve")
			end.ended(t, r.claimWasFinished(r.claims(renamedField)))
			end.recovers(t)
			end.settled(t)
		})
		t.Run("out-of-time", func(t *testing.T) {
			t.Parallel()
			r := startRename(t, newCLIRun(t), k, "acc-order-claim-slow-"+k.name, "  timeouts { delete = \"1s\" }\n", oldAddressWaits(k, 1))
			writeAliased(r.c, k.block("b", r.id, renamedField), oldAddressWaits(k, 0))
			end := r.apply(t, orderGates{claims: r.patches}, "-auto-approve")
			end.ended(t, r.claimWasUnderWay(r.claims(renamedField)))
			end.recovers(t)
			end.settled(t)
		})
		t.Run("finished", func(t *testing.T) {
			t.Parallel()
			r := startRename(t, newCLIRun(t), k, "acc-order-claim-done-"+k.name, "", oldAddressWaits(k, 1))
			writeAliased(r.c, k.block("b", r.id, renamedField), oldAddressWaits(k, 0), saysClaimed(k))
			end := r.apply(t, orderGates{}, "-auto-approve")
			end.ended(t, r.claimWasFinished(r.claims(renamedField)))
			end.recovers(t)
			end.settled(t)
		})
	})
}

// TestAccExplicitCreate_RenameDuringTheDeleteClaimsNothing checks that the
// provider rejects a claim while deletion is pending. The next apply recreates
// the object.
func TestAccExplicitCreate_RenameDuringTheDeleteClaimsNothing(t *testing.T) {
	fakeOnly(t, "it orders requests in front of the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		r := startRename(t, newCLIRun(t), k, "acc-order-delete-first-"+k.name, "")
		writeAliased(r.c, k.block("b", r.id, afterTheDelete), newAddressWaits())
		end := r.apply(t, orderGates{deleteFirst: true}, "-auto-approve")
		end.ended(t, r.deleteWasUnderWay())
		end.recovers(t, r.creates())
		end.settled(t)
	})
}

// TestAccExplicitCreate_RenameNeverDeletesAFailedClusterItClaimed checks a
// rename with and without `on_failed = "keep"`. With it, the new address can
// adopt the failed cluster unchanged. Without it, a claim that runs first fails
// and leaves a tainted row because the platform confirms creation failed.
func TestAccExplicitCreate_RenameNeverDeletesAFailedClusterItClaimed(t *testing.T) {
	fakeOnly(t, "it renames a cluster the fake fails to create")
	t.Parallel()
	for name, more := range map[string]string{"refused": "", "claimed": "  on_failed = \"keep\"\n"} {
		for _, order := range []string{"claim-first", "either"} {
			t.Run(name+"/"+order, func(t *testing.T) {
				t.Parallel()
				end := renameFailedCluster(t, "acc-order-failed-"+name+"-"+order, order == "claim-first", more)
				switch {
				case name == "refused":
					end.refusedTheFailedCluster(t, order == "claim-first")
				case order == "either":
					end.inEitherOrder(t, nil)
				default:
					end.ended(t, end.claimWasFinished(nil))
					end.recovers(t)
					end.settled(t)
				}
			})
		}
	}
}

// keptWithName returns cluster settings that retain the row on timeout. The
// fake uses the display name to decide whether the cluster enters the failed
// state after creation.
func keptWithName(display string) string {
	return "  display_name = \"" + display + "\"\n  on_create_timeout = \"keep\"\n"
}

func renameFailedCluster(t *testing.T, id string, claimFirst bool, more string) renameEnd {
	t.Helper()
	k := adoptingKinds()[2]
	extra := keptWithName(createFails) + more
	var before, after []string
	if claimFirst {
		before, after = []string{oldAddressWaits(k, 1)}, []string{oldAddressWaits(k, 0)}
	}
	c := newCLIRun(t)
	r := startRename(t, c, k, id, extra, before...)
	mustSay(t, "the first create", r.created, "the platform reports the cluster as failed")
	if state := platformRow(t, r.object())["state"]; state != "failed" {
		t.Fatalf("the cluster to rename is %v, want it failed", state)
	}
	writeAliased(c, append(after, k.block("b", id, extra))...)
	if !claimFirst {
		return r.apply(t, orderGates{}, "-auto-approve")
	}
	c.must("plan", "-out=rename.tfplan")
	// The provider reads the events only while it waits for the cluster.
	return r.apply(t, orderGates{deleteWaits: true, claims: func(req *http.Request) bool {
		return req.URL.Path == r.object()+"/runtime/events"
	}}, "rename.tfplan")
}

// refusedTheFailedCluster checks a claim without `on_failed`. If the claim runs
// first, Terraform taints its row. The next apply deletes any remaining failed
// cluster once and creates a replacement with the corrected display name.
func (e renameEnd) refusedTheFailedCluster(t *testing.T, claimFirst bool) {
	t.Helper()
	b := e.rows[e.k.resource+".b"]
	next := []string{e.deletes(), e.creates()}
	switch {
	case claimFirst || len(b) != 0 && b[0].uid == e.uid:
		want := e.claimWasFinished(nil)
		want.code, want.b[0].tainted = 1, true
		want.says = append(want.says, "Error: The cluster's create failed", "State records it, and the next plan replaces it. "+
			"With `create_before_destroy` the create would only find it again, so remove that setting first. Nothing was changed or deleted.")
		e.ended(t, want)
	case len(b) == 0:
		e.ended(t, e.claimWasRefused())
		next = []string{e.creates()}
	default:
		e.ended(t, e.deleteWasFinished(t))
	}
	if len(next) == 2 {
		mustSay(t, "the plan with the same configuration", e.c.must("plan"), e.k.resource+".b", "must be replaced", e.live)
		e.order.sentNothing("the plan with the same configuration")
	}
	writeAliased(e.c, e.k.block("b", e.id, keptWithName("renamed")))
	e.recovers(t, next...)
	e.settled(t)
}

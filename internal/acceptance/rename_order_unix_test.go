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
	"sync/atomic"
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

	mu        sync.Mutex
	gates     orderGates
	sent      []*sentWrite
	claimRead *claimReadGate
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
	// deleteFirst is the status to return on the first DELETE, after the new
	// address has read the object. The new address waits for delete-started.
	deleteFirst int
	// goneFirst writes the file delete-started once the DELETE has removed the
	// object.
	goneFirst bool
	// claimFails answers the request that claims matches, and each one like it
	// from then on, with a 403. The old address starts its delete once the create
	// at the new one has failed.
	claimFails bool

	dir                      string
	deleteBegan, deleteEnded <-chan struct{}
	claimRead                *claimReadGate
}

type claimReadGate struct {
	began chan time.Time
	reads chan time.Time
	done  chan struct{}
}

// The CLI event and the HTTP request travel independently. Compare when they
// happened, since the proxy can receive the read before the CLI output arrives.
func (g *claimReadGate) wait() bool {
	limit := time.NewTimer(gateLimit)
	defer limit.Stop()
	defer close(g.done)
	var began time.Time
	select {
	case began = <-g.began:
	case <-limit.C:
		return false
	}
	for {
		select {
		case read := <-g.reads:
			if !read.Before(began) {
				return true
			}
		case <-limit.C:
			return false
		}
	}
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
	if opens && gates.claimFails {
		http.Error(w, `{"message":"no"}`, http.StatusForbidden)
		return
	}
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
	if opens && gates.deleteFirst != 0 {
		o.tell(gates.dir, deleteStarted)
		if !gates.claimRead.wait() {
			o.t.Error("the claim did not read the object during the delete")
		}
		if gates.deleteFirst == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "3")
		}
		o.mu.Lock()
		write.status = gates.deleteFirst
		o.mu.Unlock()
		http.Error(w, `{"message":"delete refused"}`, gates.deleteFirst)
		return
	}
	read := o.readForClaim(r)
	readAt := time.Now()
	o.forward(w, r, write)
	if read != nil {
		select {
		case read.reads <- readAt:
		case <-read.done:
		}
	}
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

func (o *claimDeleteOrder) readForClaim(r *http.Request) *claimReadGate {
	if r.Method != http.MethodGet || r.URL.Path != o.object {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.claimRead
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
	if opens && !gates.claimFails {
		if gates.deleteFirst != 0 {
			o.claimRead = gates.claimRead
		}
		o.gates = orderGates{}
	}
	return gates, write, opens
}

// arrange sets the gates. It reports whether earlier ones never opened.
func (o *claimDeleteOrder) arrange(gates orderGates) (unopened bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	unopened = o.gates.claims != nil || o.gates.deleteFirst != 0 || o.gates.goneFirst
	o.gates = gates
	o.claimRead = nil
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
	claim        string
	claimBegan   chan<- time.Time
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
		Message    string    `json:"@message"`
		At         time.Time `json:"@timestamp"`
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
		if change == s.claim {
			s.claimBegan <- m.At
			s.claim = ""
		}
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
	read := &claimReadGate{began: make(chan time.Time, 1), reads: make(chan time.Time, 16), done: make(chan struct{})}
	stream := &applyStream{
		began: map[string]chan struct{}{deletes + " delete": began},
		ended: map[string]chan struct{}{deletes + " delete": ended, claims + " create": claimed},
		claim: claims + " create", claimBegan: read.began,
	}
	gates.dir, gates.deleteBegan, gates.deleteEnded = c.dir, began, ended
	gates.claimRead = read
	o.arrange(gates)
	if gates.claimFails {
		go func() {
			o.await(claimed, "the create at the new address never ended")
			o.tell(gates.dir, claimStarted)
		}()
	}
	cmd := c.command(append([]string{"apply", "-json"}, args...)...)
	cmd.Stdout, cmd.Stderr = stream, stream
	err := cmd.Run()
	if o.arrange(orderGates{}) && !gates.claimFails {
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
		"is moving to another address", "Nothing was deleted, and the row stays in state", "add a `moved` block", "terraform state rm '<old address>'",
	}}
}

// deleteWasUnderWay returns the expected refusal of a claim while deletion is
// in progress.
func (r rename) deleteWasUnderWay() wantedEnd {
	return wantedEnd{code: 1, sent: []string{r.deletes()}, says: []string{deletedElsewhere, "the next apply creates a new one"}}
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
// timings. If the delete starts while the new address looks for the object, or
// before the claim's PATCH returns, it waits and
// then drops the old row without deleting the object, as it does once the claim
// is complete. If its own timeout ends first, it fails and both rows stay.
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
		t.Run("looking", func(t *testing.T) {
			t.Parallel()
			r := startRename(t, newCLIRun(t), k, "acc-order-claim-looks-"+k.name, "", oldAddressWaits(k, 1))
			writeAliased(r.c, k.block("b", r.id, renamedField), oldAddressWaits(k, 0))
			r.c.must("plan", "-out=rename.tfplan")
			// The apply of a saved plan reads the object once when it plans the create
			// again. The create's own search is the second read.
			var reads atomic.Int32
			end := r.apply(t, orderGates{deleteWaits: true, claims: func(req *http.Request) bool {
				return req.Method == http.MethodGet && req.URL.Path == r.object() && reads.Add(1) == 2
			}}, "rename.tfplan")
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
			// The next apply can refresh the old row before it knows of the new one. It
			// is refused then. It never deletes the object, and the printed steps keep
			// it in either order.
			r.appliesAgain(t, "-parallelism=1")
			if _, both := r.c.heldRows()[k.resource+".a"]; both {
				r.c.must("state", "rm", k.resource+".a")
			}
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

const repeatedMove = "This plan could delete an object that is moving to another address"

// appliesAgain runs the same configuration again after a move stopped. The plan
// is refused, or it drops the old row. Neither sends anything.
func (r rename) appliesAgain(t *testing.T, args ...string) (refused bool) {
	t.Helper()
	out, code := r.c.runCode(append([]string{"apply", "-auto-approve"}, args...)...)
	r.order.sentNothing("the same apply again")
	if live := fakeUID(t, r.object()); live != r.uid {
		t.Fatalf("the same apply again left uid %q, want %s:\n%s", live, r.uid, out)
	}
	if code != 0 {
		mustSay(t, "the same apply again", out, repeatedMove, fmt.Sprintf("%q", r.id), "terraform state rm '<old address>'")
	}
	return code != 0
}

// readsTwice matches the reads of these objects from the second one on. The
// apply of a saved plan reads each object once when it plans the create again.
// The create's own search is the second read.
func readsTwice(objects ...string) func(*http.Request) bool {
	var reads sync.Map
	return func(req *http.Request) bool {
		if req.Method != http.MethodGet || !slices.Contains(objects, req.URL.Path) {
			return false
		}
		n, _ := reads.LoadOrStore(req.URL.Path, new(atomic.Int32))
		count, ok := n.(*atomic.Int32)
		return ok && count.Add(1) >= 2
	}
}

// TestAccExplicitCreate_AFailedCreateKeepsTheObject starts the old address's
// delete only after the create at the new one has failed. It sends nothing and
// keeps its row. The same apply again is refused, and the steps that the error
// prints finish the move. Without the new address, the object can be deleted.
func TestAccExplicitCreate_AFailedCreateKeepsTheObject(t *testing.T) {
	fakeOnly(t, "it orders requests in front of the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		for _, way := range []string{"moved", "state-rm", "destroy"} {
			t.Run(way, func(t *testing.T) {
				t.Parallel()
				r := startRename(t, newCLIRun(t), k, "acc-order-failed-create-"+k.name+"-"+way, "", oldAddressWaits(k, 1))
				b := k.block("b", r.id, "")
				writeAliased(r.c, b, oldAddressWaits(k, 0))
				r.c.must("plan", "-out=rename.tfplan")
				end := r.apply(t, orderGates{claimFails: true, claims: readsTwice(r.object())}, "rename.tfplan")
				end.ended(t, wantedEnd{code: 1, a: []heldRow{{uid: r.uid}}, live: r.uid, says: []string{
					"is moving to another address", "that create failed or ended without taking it over", "Nothing was deleted", "add a `moved` block", "terraform state rm '<old address>'",
				}})
				for _, args := range [][]string{nil, {"-parallelism=1"}} {
					if !r.appliesAgain(t, args...) {
						t.Error("the same apply again went through, want a refusal")
					}
				}
				switch way {
				case "moved":
					writeAliased(r.c, b, fmt.Sprintf("moved {\n  from = %[1]s.a\n  to = %[1]s.b\n}\n", k.resource))
				case "state-rm":
					r.c.must("state", "rm", k.resource+".a")
				case "destroy":
					writeAliased(r.c, "")
					r.c.must("destroy", "-auto-approve")
					if left := k.object(t, r.id); left != "" {
						t.Errorf("destroy left %s", left)
					}
					requireNoManagedState(t, r.c)
					return
				}
				end.recovers(t)
				end.settled(t)
			})
		}
	})
}

// Three addresses shift like a counted list that drops its first ID, and both
// creates fail. The step that the error prints for such a list then keeps the
// objects whose IDs stay. A counted resource can't be used here, because the
// order needs a dependency on the last address alone.
func TestAccExplicitCreate_AFailedShiftKeepsTheObjects(t *testing.T) {
	fakeOnly(t, "it orders requests in front of the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		c := newCLIRun(t)
		id := func(n string) string { return "acc-order-shift-" + k.name + "-" + n }
		object := func(n string) string { return k.collection + "/" + id(n) }
		order := orderInFrontOf(t, c, object("z"))
		c.destroyOnCleanup()
		const createFirst = "  lifecycle {\n    create_before_destroy = true\n  }\n"
		last := strings.ReplaceAll(oldAddressWaits(k, 1), k.resource+".a", k.resource+".c")
		writeAliased(c, k.block("a", id("x"), createFirst), k.block("b", id("y"), createFirst), k.block("c", id("z"), createFirst), last)
		c.must("apply", "-auto-approve")
		uids := map[string]string{"y": fakeUID(t, object("y")), "z": fakeUID(t, object("z"))}
		kept := func(step string) {
			t.Helper()
			for n, uid := range uids {
				if live := fakeUID(t, object(n)); live != uid {
					t.Fatalf("%s left uid %q for %s, want %s", step, live, n, uid)
				}
			}
		}
		writeAliased(c, k.block("a", id("y"), createFirst), k.block("b", id("z"), createFirst), oldAddressWaits(k, 0))
		c.must("plan", "-out=shift.tfplan")
		order.take()
		out, code := order.apply(c, orderGates{claimFails: true, claims: readsTwice(object("y"), object("z"))}, k.resource+".c", k.resource+".b", "shift.tfplan")
		if code != 1 {
			t.Errorf("the shift exited %d, want 1:\n%s", code, out)
		}
		mustSay(t, "the shift", out, "is moving to another address", "In a counted list, first do that for every address whose ID")
		kept("the shift")
		out, code = c.runCode("apply", "-auto-approve")
		if code != 1 {
			t.Errorf("the same apply again exited %d, want a refusal:\n%s", code, out)
		}
		mustSay(t, "the same apply again", out, repeatedMove)
		kept("the same apply again")
		order.sentNothing("the failed shift and the refused one")
		c.must("state", "rm", k.resource+".b", k.resource+".c")
		c.must("apply", "-auto-approve")
		kept("the printed steps")
		if left := k.object(t, id("x")); left != "" {
			t.Errorf("the ID that left the list is still there: %s", left)
		}
		c.must("plan", "-detailed-exitcode")
	})
}

// The claim reads the old UID while the delete is pending. Once DELETE returns
// 403, the claim can take over that UID and the next apply drops the old row.
func TestAccExplicitCreate_RenameTakesOverAfterARefusedDelete(t *testing.T) {
	fakeOnly(t, "it orders requests in front of the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		r := startRename(t, newCLIRun(t), k, "acc-order-delete-first-"+k.name, "")
		writeAliased(r.c, k.block("b", r.id, afterTheDelete), newAddressWaits())
		end := r.apply(t, orderGates{deleteFirst: http.StatusForbidden}, "-auto-approve")
		held := []heldRow{{uid: r.uid}}
		want := wantedEnd{code: 1, a: held, b: held, live: r.uid,
			sent: []string{r.deletes() + " answered 403"}, says: []string{"403 Forbidden"}}
		end.ended(t, want)
		r.apply(t, orderGates{}, "-auto-approve").inEitherOrder(t, nil)
	})
}

// The first DELETE is rate limited after the claim reads the old UID. The
// create waits through Retry-After and uses a new UID once deletion finishes.
func TestAccExplicitCreate_RenameWaitsForARateLimitedDelete(t *testing.T) {
	fakeOnly(t, "it orders requests in front of the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		r := startRename(t, newCLIRun(t), k, "acc-order-delete-retry-"+k.name, "")
		writeAliased(r.c, k.block("b", r.id, afterTheDelete), newAddressWaits())
		end := r.apply(t, orderGates{deleteFirst: http.StatusTooManyRequests}, "-auto-approve")
		want := end.deleteWasFinished(t)
		want.sent = append([]string{r.deletes() + " answered 429"}, want.sent...)
		end.ended(t, want)
		end.recovers(t)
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

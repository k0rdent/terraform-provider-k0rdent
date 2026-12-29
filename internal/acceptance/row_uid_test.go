package acceptance

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// tokenRewritten is the plan diagnostic for a cluster whose create token
// differs from the configured token.
const tokenRewritten = "The cluster's create token tag will be written"

// setBackToken is what a create says over an object that has another token.
const setBackToken = "Set `create_token` back"

// TestWritesToSeesEveryChange checks that writesTo detects writes to the
// object, its subpaths, and its collection and ignores reads.
func TestWritesToSeesEveryChange(t *testing.T) {
	t.Parallel()
	const object = "/v1/things/one"
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		for at, want := range map[string]bool{
			object: true, object + "/cancel": true, "/v1/things": true, "/v1/things/other": false, object + "-more": false, "/v1": false,
		} {
			if got := writesTo(method, at, object); got != want {
				t.Errorf("%s %s counts as a write: %t, want %t", method, at, got, want)
			}
		}
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		if writesTo(method, object, object) {
			t.Errorf("%s counts as a write", method)
		}
	}
}

// adoptLine is the configuration line in the error that enables adoption.
func adoptLine(uid string) string { return fmt.Sprintf("adopt_uid = %q", uid) }

// leaves runs a command after another deployment has reused the missing
// object's name. The command must produce the expected result without changing
// the other deployment's object.
func (c *cliRun) leaves(object string, want int, says string, args ...string) {
	c.t.Helper()
	c.leavesAfter(nil, object, want, says, args...)
}

// leavesAfter is leaves for a command that has to send these writes to the
// object's collection, and no others.
func (c *cliRun) leavesAfter(writes []string, object string, want int, says string, args ...string) {
	c.t.Helper()
	before := platformRow(c.t, object)
	sentOnly := c.sendsOnly(writes, object)
	c.step("act on another deployment's object", want, says, args...)
	sentOnly(strings.Join(args, " "))
	if after := platformRow(c.t, object); !reflect.DeepEqual(after, before) {
		c.t.Errorf("%v changed another deployment's object from %v to %v", args, before, after)
	}
}

// sendsNothingTo puts a proxy in front of the address this run uses. The function
// it returns takes the proxy out again, and fails if this run sent a write to the
// object or to its collection, whatever the method and the ID in it.
func (c *cliRun) sendsNothingTo(object string) func(step string) {
	c.t.Helper()
	return c.sendsOnly(nil, object)
}

// sendsOnly is sendsNothingTo with the writes that are wanted, in order.
func (c *cliRun) sendsOnly(want []string, object string) func(step string) {
	c.t.Helper()
	through := c.endpoint()
	var mu sync.Mutex
	var writes []string
	proxyClusterRequestsTo(c.t, c, through, nil, func(_ http.ResponseWriter, req *http.Request) bool {
		if writesTo(req.Method, req.URL.Path, object) {
			mu.Lock()
			defer mu.Unlock()
			writes = append(writes, req.Method+" "+req.URL.Path)
		}
		return false
	})
	return func(step string) {
		c.t.Helper()
		c.addEnv(provider.EnvVar("ENDPOINT"), through)
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(writes, want) {
			c.t.Errorf("%s sent %q, want %q and no other write", step, writes, want)
		}
	}
}

// writesTo is whether a request can change an object, or make one beside it.
func writesTo(method, at, object string) bool {
	if method == http.MethodGet || method == http.MethodHead {
		return false
	}
	return at == path.Dir(object) || at == object || strings.HasPrefix(at, object+"/")
}

// endpoint is the address this run's provider uses.
func (c *cliRun) endpoint() string {
	for _, set := range slices.Backward(c.env) {
		if address, ok := strings.CutPrefix(set, provider.EnvVar("ENDPOINT")+"="); ok {
			return address
		}
	}
	return endpoint
}

// heldRow represents one state row at an address. Its UID can appear in public
// attributes or private data. Some kinds omit the public UID, and an
// interrupted run can lose private data.
type heldRow struct {
	uid     string
	tainted bool
	deposed bool // The old copy of a create_before_destroy replacement.
	// publicOnly is a row that lost the UID in its private data.
	publicOnly bool
}

// rowsAt is every row that state has at the address. A state that can't be read
// fails the test, and only a state file that isn't there counts as empty.
func (c *cliRun) rowsAt(address string) (rows []heldRow) {
	c.t.Helper()
	return c.heldRows()[address]
}

// heldRows is every row of this provider's resources in state, by address.
func (c *cliRun) heldRows() map[string][]heldRow {
	c.t.Helper()
	out, code := c.runCode("state", "pull")
	if code != 0 && strings.Contains(out, "No state file was found") || code == 0 && strings.TrimSpace(out) == "" {
		return nil
	}
	if code != 0 {
		c.t.Fatalf("state couldn't be read: exit %d:\n%s", code, out)
	}
	rows, err := rowsIn(out)
	if err != nil {
		c.t.Fatalf("state: %v:\n%s", err, out)
	}
	return rows
}

// rowsIn reads the provider's resource rows from state and reports an error if
// a row's public and private UIDs differ.
func rowsIn(raw string) (map[string][]heldRow, error) {
	var state struct {
		Resources []struct {
			Mode, Type, Name string
			Instances        []struct {
				Status, Deposed string
				Private         []byte
				Attributes      struct{ UID string }
			}
		}
	}
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return nil, err
	}
	rows := map[string][]heldRow{}
	for _, r := range state.Resources {
		if r.Mode != "managed" || !strings.HasPrefix(r.Type, provider.ProviderTypeName+"_") {
			continue
		}
		address := r.Type + "." + r.Name
		for _, i := range r.Instances {
			private, err := privateTextIn(i.Private, "uid")
			if err != nil {
				return nil, err
			}
			public := i.Attributes.UID
			if private != "" && public != "" && private != public {
				return nil, fmt.Errorf("%s publishes uid %q and has %q in private data", address, public, private)
			}
			rows[address] = append(rows[address], heldRow{
				uid: cmp.Or(private, public), tainted: i.Status == "tainted", deposed: i.Deposed != "", publicOnly: private == "" && public != "",
			})
		}
	}
	return rows, nil
}

// besideRow is everything that a state has in its resources, except the one at
// the address.
func besideRow(raw, address string) ([]map[string]any, error) {
	var state struct{ Resources []map[string]any }
	err := json.Unmarshal([]byte(raw), &state)
	return slices.DeleteFunc(state.Resources, func(r map[string]any) bool {
		return r["mode"] == "managed" && fmt.Sprintf("%v.%v", r["type"], r["name"]) == address
	}), err
}

// TestRowsInTellsRowsApart checks that the tests can detect a wrong UID, a
// deposed copy, and a lost row.
func TestRowsInTellsRowsApart(t *testing.T) {
	t.Parallel()
	private := func(uid string) string {
		inner := mustJSON(t, map[string][]byte{"uid": mustJSON(t, uid)})
		return string(mustJSON(t, []byte(inner)))
	}
	state := func(name, instances string) string {
		return fmt.Sprintf(`{"mode":"managed","type":%q,"name":%q,"instances":[%s]}`, networkType, name, instances)
	}
	whole := func(resources ...string) string { return `{"resources":[` + strings.Join(resources, ",") + `]}` }
	for name, tc := range map[string]struct {
		instances string
		want      []heldRow
	}{
		"private only":    {`{"private":` + private("one") + `,"attributes":{}}`, []heldRow{{uid: "one"}}},
		"both alike":      {`{"private":` + private("one") + `,"attributes":{"uid":"one"}}`, []heldRow{{uid: "one"}}},
		"public only":     {`{"attributes":{"uid":"one"}}`, []heldRow{{uid: "one", publicOnly: true}}},
		"no uid":          {`{"attributes":{}}`, []heldRow{{}}},
		"two that differ": {`{"private":` + private("one") + `,"attributes":{"uid":"two"}}`, nil},
		"a deposed copy": {`{"status":"tainted","private":` + private("two") + `},{"deposed":"00ab","private":` + private("one") + `}`,
			[]heldRow{{uid: "two", tainted: true}, {uid: "one", deposed: true}}},
	} {
		rows, err := rowsIn(whole(state("a", tc.instances)))
		if (err != nil) != (tc.want == nil) || !slices.Equal(rows[networkType+".a"], tc.want) {
			t.Errorf("%s reads as %+v, %v, want %+v", name, rows, err, tc.want)
		}
	}

	row, sibling := state("a", `{"attributes":{}}`), state("b", `{"attributes":{}}`)
	before, err := besideRow(whole(row, sibling), networkType+".a")
	if err != nil {
		t.Fatal(err)
	}
	for after, same := range map[string]bool{
		whole(sibling): true, whole(row): false, whole(row, sibling): true, whole(state("b", `{"attributes":{"id":"x"}}`)): false,
	} {
		beside, err := besideRow(after, networkType+".a")
		if err != nil || reflect.DeepEqual(beside, before) != same {
			t.Errorf("%s counts as the same rows beside a: %t, want %t (%v)", after, !same, same, err)
		}
	}
}

// privateText is one of the provider's private values in a row, "" for none.
func privateText(t *testing.T, private []byte, name string) (value string) {
	t.Helper()
	value, err := privateTextIn(private, name)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func privateTextIn(private []byte, name string) (value string, err error) {
	if len(private) == 0 {
		return "", nil
	}
	var keys map[string][]byte
	if err := json.Unmarshal(private, &keys); err != nil {
		return "", fmt.Errorf("reading private state: %w", err)
	}
	if raw, found := keys[name]; found {
		if err := json.Unmarshal(raw, &value); err != nil {
			return "", fmt.Errorf("reading %s from private state: %w", name, err)
		}
	}
	return value, nil
}

// requireRow fails unless state has one row at the address, with this UID, and
// it's the current one.
func (c *cliRun) requireRow(address, uid, when string) {
	c.t.Helper()
	if rows := c.rowsAt(address); uid == "" || len(rows) != 1 || rows[0].uid != uid || rows[0].deposed {
		c.t.Fatalf("%s state holds %+v at %s, want one row with uid %q", when, rows, address, uid)
	}
}

// holds checks that state has one row at the address, for the object the platform
// has now, and returns its UID. Private data has to have it, since not every kind
// publishes one.
func (c *cliRun) holds(address, object string) string {
	c.t.Helper()
	live := fakeUID(c.t, object)
	c.requireRow(address, live, "with "+object+" on the platform,")
	if held := c.heldUID(address); held != live {
		c.t.Fatalf("private data at %s holds uid %q, want %q", address, held, live)
	}
	return live
}

// outlivesTheKill fails if a killed run lost its state file. What follows would
// then start from an empty state and say nothing about the row.
func (c *cliRun) outlivesTheKill(address string) {
	c.t.Helper()
	if len(c.rowsAt(address)) != 1 {
		raw, err := os.ReadFile(filepath.Join(c.dir, "terraform.tfstate"))
		c.t.Fatalf("the kill cost the run its state file, which has %d bytes and no %s any more (%v)", len(raw), address, err)
	}
}

// onlyDropsTheRow tests destroy after another deployment reuses the original
// object's name. The row must contain the original UID. Run without refresh
// because refresh would drop the row before delete runs. Destroy must preserve
// the new object and every other row. Restore the original row for the next
// command.
func (c *cliRun) onlyDropsTheRow(address, object, uid string) {
	c.t.Helper()
	if live := fakeUID(c.t, object); uid == live {
		c.t.Fatalf("the object that's gone and the other one both have uid %q", uid)
	}
	c.requireRow(address, uid, "before the destroy")
	whole := c.must("state", "pull")
	c.leaves(object, 0, "sent nothing to it", "destroy", "-auto-approve", "-refresh=false", "-target="+address)
	if rows := c.rowsAt(address); len(rows) != 0 {
		c.t.Errorf("the destroy left %+v at %s", rows, address)
	}
	before, errBefore := besideRow(whole, address)
	after, errAfter := besideRow(c.must("state", "pull"), address)
	if err := errors.Join(errBefore, errAfter); err != nil || !reflect.DeepEqual(after, before) {
		c.t.Errorf("the destroy of %s changed the rows beside it from %v to %v (%v)", address, before, after, err)
	}
	writeFile(c.t, filepath.Join(c.dir, "whole.tfstate"), whole)
	c.must("state", "push", "-force", "whole.tfstate")
	c.requireRow(address, uid, "after it was put back,")
}

// deletesOnce destroys the object of the row, with one delete.
func (c *cliRun) deletesOnce(object string, args ...string) {
	c.t.Helper()
	deletes := countRequests(c.t, http.MethodDelete, object)
	c.step("destroy the row's object", 0, "", append([]string{"destroy", "-auto-approve"}, args...)...)
	deletes(1)
	awaitFakeGone(c.t, object)
}

// replacesOnce runs a replacement of the row's object under the same name, with
// one delete. The row has to hold the new object afterwards.
func (c *cliRun) replacesOnce(address, object string, args ...string) {
	c.t.Helper()
	before := fakeUID(c.t, object)
	deletes := countRequests(c.t, http.MethodDelete, object)
	c.step("replace the row's object", 0, "1 added, 0 changed, 1 destroyed", args...)
	deletes(1)
	if after := fakeUID(c.t, object); after == before || c.heldUID(address) != after {
		c.t.Errorf("%v left uid %s, state holds %s, and it was %s before", args, after, c.heldUID(address), before)
	}
}

// leavesRemade puts another object with these tags under the name of the row's
// object. A destroy only drops the row. Unless the tags hold the configured
// token, an apply refuses the object.
func (c *cliRun) leavesRemade(typ, object string, tags map[string]string) {
	c.t.Helper()
	uid := remadeOutside(c.t, typ, object, tags)
	c.onlyDropsTheRow(typ+".test", object, uid)
	c.leaves(object, 1, "already exists", "apply", "-auto-approve")
	c.leaves(object, 0, "", "destroy", "-auto-approve")
	requireNoManagedState(c.t, c)
	removeInterruptedReplacementFromFake(c.t, object)
}

func platformRow(t *testing.T, object string) map[string]any {
	t.Helper()
	status, body, err := readFake(object)
	var row map[string]any
	if err == nil {
		err = json.Unmarshal(body, &row)
	}
	if err != nil || status != http.StatusOK {
		t.Fatalf("reading %s: %d %s %v", object, status, body, err)
	}
	return row
}

// awaitSettled waits until the platform has finished its work on the object. A
// change that failed leaves a cluster failed, and some kinds report no state.
func awaitSettled(t *testing.T, object string) {
	t.Helper()
	var state any
	if !testwait.Within(t.Context(), 10*time.Second, 20*time.Millisecond, func(context.Context) bool {
		state = platformRow(t, object)["state"]
		return state == nil || state == "active" || state == "failed"
	}) {
		t.Fatalf("%s never settled, last %v", object, state)
	}
}

// remadeOutside deletes an object outside Terraform and creates another with
// the same name and the supplied tags. It returns the original UID.
func remadeOutside(t *testing.T, typ, object string, tags map[string]string) string {
	t.Helper()
	bodies := map[string]string{
		networkType:       `{"id":%q,"type":"infiniband","infiniband":{"partition":"other"},"tags":%s}`,
		securityGroupType: `{"id":%q,"tags":%s}`,
		clusterType: `{"id":%q,"tags":%s,"clusterType":"` + clusterTypeRef + `","displayName":"another tool's",` +
			`"nodePools":[{"id":"` + accWorkerPool + `","nodeCount":2}]}`,
	}
	if bodies[typ] == "" {
		t.Fatalf("no body for a %s", typ)
	}
	awaitSettled(t, object)
	before := fakeUID(t, object)
	removeInterruptedReplacementFromFake(t, object)
	collection, id := path.Split(object)
	if err := postFake(strings.TrimSuffix(collection, "/"), fmt.Sprintf(bodies[typ], id, mustJSON(t, tags))); err != nil {
		t.Fatal(err)
	}
	awaitFakeState(t, object, "active")
	if fakeUID(t, object) == before {
		t.Fatalf("%s has its old uid", object)
	}
	t.Cleanup(func() { removeInterruptedReplacementFromFake(t, object) })
	return before
}

package provider

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// renamedWorld models a row whose configuration requests a new name and the
// object, if any, already under that name.
type renamedWorld struct {
	*ownedWorld
	r ownership.Replacement
	// own records the original object's ID and UID. next records the ID and
	// UID at the new name.
	own, next struct{ id, uid string }
}

func newRenamedWorld(t *testing.T, r ownership.Replacement, n int, api *fake.Transport) *renamedWorld {
	t.Helper()
	return newRenamedWorldWith(t, r, n, api, nil)
}

// newRenamedWorldWith is newRenamedWorld with more in every configuration.
func newRenamedWorldWith(t *testing.T, r ownership.Replacement, n int, api *fake.Transport, more map[string]any) *renamedWorld {
	t.Helper()
	cell := ownership.Cell{Kind: r.Kind, Row: r.Row, Live: ownership.Ready, Proof: ownership.NoProof, Command: r.Command}
	w := &renamedWorld{ownedWorld: newOwnedWorld(t, cell, n, api), r: r}
	maps.Copy(w.kind.config, more)
	w.seed()
	w.createFirst, w.skipRefresh = r.Order == ownership.CreateFirst, r.NoRefresh
	w.own.id, w.own.uid = w.at, w.uid
	w.next.id = w.id + "-b"
	if r.Proof == ownership.DerivedProof {
		w.next.id = w.derivedID()
	}
	if r.Late {
		w.between = w.arrives
	} else {
		w.arrives()
	}
	w.config = w.renamed()
	return w
}

// derivedID is the ID that the configuration's token derives.
func (w *renamedWorld) derivedID() string {
	target := clusterTarget{region: formalRegion, project: ownedOrg}
	if project, scoped := w.kind.config[nameProject].(string); scoped {
		target.project = project
	}
	return derivedIDScope{target, w.kind.suffix}.derive(w.derivingToken())
}

// renamed is the configuration with the new name. A peering also gets another
// remote VPC, since the platform allows one peering in each direction.
func (w *renamedWorld) renamed() map[string]any {
	out := maps.Clone(w.kind.config)
	out["id"] = w.next.id
	switch w.r.Proof {
	case ownership.TokenProof, ownership.OtherToken:
		out[createTokenAttribute] = ownedToken
	case ownership.DerivedProof:
		out[createTokenAttribute] = w.derivingToken()
		delete(out, "id")
	case ownership.UIDProof:
		out[adoptUIDAttribute] = w.next.uid
	case ownership.OtherUID:
		out[adoptUIDAttribute] = foreignUID
	}
	if w.kind.suffix == vpcPeeringResourceSuffix {
		out[nameRemoteVPC] = anotherRemoteVPC
	}
	if _, guarded := w.core().start().obj.AttributeTypes[allowReplaceAttribute]; guarded {
		out[allowReplaceAttribute] = true
	}
	if w.r.Command == ownership.KeepFailed {
		out[onFailedAttribute] = failedKept
	}
	return out
}

const anotherRemoteVPC = ownedRegionPath + "/projects/other/networking/vpcs/vpc-another"

// arrives puts the case's object under the new name.
func (w *renamedWorld) arrives() {
	w.t.Helper()
	switch w.r.There {
	case ownership.Absent:
		return
	case ownership.Unreadable:
		w.p.refuseReadsOf(w.kind.collection + "/" + w.next.id)
		return
	}
	body := maps.Clone(w.p.posted.body)
	delete(body, "tags")
	body["id"] = w.next.id
	ends := settledState
	switch w.r.There {
	case ownership.Deleting:
		body["displayName"] = markDeletesSlowly
	case ownership.FailedUnknown:
		body["displayName"], ends = markCreateFails, failedState
	}
	if token := w.tokenThere(); token != "" {
		body["tags"] = map[string]any{createTokenTag(): token}
	}
	if w.kind.suffix == vpcPeeringResourceSuffix {
		body["remoteVpc"] = anotherRemoteVPC
	}
	w.p.must(http.MethodPost, w.p.posted.path, body)
	path := w.kind.collection + "/" + w.next.id
	if w.cell.Kind.Settles {
		w.p.await(path, ends)
	}
	w.next.uid = w.uidUnder(w.next.id)
	switch {
	case w.r.There == ownership.Deleting:
		w.p.must(http.MethodDelete, path, nil)
	case w.r.Proof == ownership.OwnedByPlatform:
		w.p.showAs(w.next.uid, w.platformMade)
	case w.r.Differs:
		w.p.showAs(w.next.uid, func(o map[string]any) { maps.Copy(o, anotherSetting()[w.cell.Kind.Name]) })
	}
}

// anotherSetting provides a different value for one immutable setting
// of each resource type.
func anotherSetting() map[string]map[string]any {
	const anotherType = ownedRegionPath + "/compute/cluster-types/another/versions/abababab-0000-4000-8000-000000000001"
	return map[string]map[string]any{
		ownership.Cluster:       {"clusterType": anotherType},
		ownership.InstanceGroup: {"clusterType": anotherType},
		ownership.FileStore:     {"shareType": "another"},
		ownership.Network:       {"evpn": map[string]any{"type": "l2vpn"}},
		ownership.Subnet:        {"prefixLength": 25},
		ownership.VPCPeering:    {"displayName": "another"},
		ownership.Project:       {"region": "another"},
	}
}

// tokenThere is the token the object under the new name carries.
func (w *renamedWorld) tokenThere() string {
	if !w.cell.Kind.Tagged {
		return ""
	}
	switch w.r.Proof {
	case ownership.TokenProof:
		return ownedToken
	case ownership.DerivedProof:
		return w.derivingToken()
	case ownership.OtherToken:
		return foreignToken
	}
	return ""
}

func (w *renamedWorld) uidUnder(id string) string {
	w.t.Helper()
	at := w.at
	defer func() { w.at = at }()
	w.at = id
	return w.liveUID()
}

// ended is where the command left the case.
func (w *renamedWorld) ended(done coreRun) ownership.ReplacementEnd {
	w.t.Helper()
	out := ownership.ReplacementEnd{Exit: ownership.Succeeds, Sent: w.sent(), Row: ownership.BoundElsewhere, Own: ownership.Gone}
	switch {
	case len(done.planErrs) > 0:
		out.Exit = ownership.PlanFails
	case len(done.applyErrs) > 0:
		out.Exit = ownership.ApplyFails
	}
	if w.uidUnder(w.own.id) == w.own.uid {
		out.Own = ownership.Untouched
	}
	switch {
	case done.row == nil:
		out.Row = ownership.Dropped
	case w.boundTo(done.row) == w.own.uid && done.row.tainted == w.row.tainted:
		out.Row = ownership.Kept
	case w.boundTo(done.row) == w.uidUnder(w.next.id) && !done.row.tainted:
		out.Row = ownership.Bound
	}
	return out
}

// check runs the command and compares its end with the expected one.
func (w *renamedWorld) check() {
	w.t.Helper()
	done := w.run()
	got := w.ended(done)
	want, rule := w.r.End()
	got.Says = want.Says
	if got != want {
		w.t.Errorf("rule %d: got %+v, want %+v\nplan %q %q\napply %q %q", rule, got, want, done.planErrs, done.planWarns, done.applyErrs, done.applyWarn)
	}
	if w.next.uid != "" && w.r.There != ownership.Deleting && w.uidUnder(w.next.id) != w.next.uid {
		w.t.Error("the object under the new name is another one now")
	}
	if says := want.Says.Plan; !strings.Contains(strings.Join(done.planWarns, "\n"), says) {
		w.t.Errorf("no warning of the plan says %q: %q", says, done.planWarns)
	}
	// Only the first plan has the row, and Terraform shows only its warnings.
	if want.Row == ownership.Kept && !w.r.Late && w.r.Row == ownership.ReadyRow && w.r.There != ownership.Unreadable {
		w.warnsOfTheRefusal(done)
	}
	if says := want.Says.Apply; !strings.Contains(strings.Join(done.applyErrs, "\n"), says) {
		w.t.Errorf("no error of the apply says %q: %q", says, done.applyErrs)
	}
}

func (w *renamedWorld) warnsOfTheRefusal(done coreRun) {
	w.t.Helper()
	containsAll(w.t, "the first plan's warnings", strings.Join(done.planWarns, "\n"), "Apply refuses that, sends nothing and keeps the row")
}

// keepsItsOwn is a replacement that is refused before anything is sent.
func (w *renamedWorld) keepsItsOwn() coreRun {
	w.t.Helper()
	done := w.run()
	if got, want := w.ended(done), (ownership.ReplacementEnd{
		Exit: ownership.ApplyFails, Row: ownership.Kept, Own: ownership.Untouched,
	}); got != want {
		w.t.Errorf("got %+v, want %+v\nplan %q %q\napply %q", got, want, done.planErrs, done.planWarns, done.applyErrs)
	}
	return done
}

// TestOwnershipReplacement runs the two-name cases supported by the Terraform
// model. The model doesn't support `create_before_destroy`.
func TestOwnershipReplacement(t *testing.T) {
	t.Parallel()
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	for n, r := range ownership.Replacements() {
		if r.Order == ownership.DeleteFirst {
			t.Run(r.Name(), func(t *testing.T) {
				t.Parallel()
				newRenamedWorld(t, r, n, api).check()
			})
		}
	}
}

// TestAReplacementComparesTheSSHUsers checks an immutable setting that
// requires an additional read to compare SSH users.
func TestAReplacementComparesTheSSHUsers(t *testing.T) {
	t.Parallel()
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"
	users := func(name string) map[string]any {
		return map[string]any{nameSSHAccess: []any{map[string]any{"username": name, "ssh_public_keys": []any{key}}}}
	}
	n := 0
	for _, kind := range ownership.Kinds() {
		if kind.Name != ownership.Cluster && kind.Name != ownership.InstanceGroup {
			continue
		}
		for _, row := range []ownership.Row{ownership.ReadyRow, ownership.TaintedRow} {
			for asked, differs := range map[string]bool{"ops": false, "dev": true} {
				n++
				at := n
				t.Run(fmt.Sprintf("%s/%s/differs=%t", kind.Name, row, differs), func(t *testing.T) {
					t.Parallel()
					w := newRenamedWorldWith(t, ownership.Replacement{
						Kind: kind, Row: row, Order: ownership.DeleteFirst, There: ownership.Ready,
						Proof: ownership.UIDProof, Differs: differs, Command: ownership.Apply,
					}, at, api, users("ops"))
					clear(w.p.shown)
					maps.Copy(w.config, users(asked))
					w.check()
				})
			}
		}
	}
}

// changesAfterThePlan lists changes that can prevent adoption between planning
// and deletion. If the create would fail, the provider must keep
// the original object.
var changesAfterThePlan = []struct {
	name   string
	proof  ownership.Proof
	kinds  func(k ownership.Kind) bool
	change func(w *renamedWorld)
}{
	{"another object has the name", ownership.UIDProof, func(ownership.Kind) bool { return true }, func(w *renamedWorld) {
		path := w.kind.collection + "/" + w.next.id
		body := maps.Clone(w.p.posted.body)
		delete(body, "tags")
		body["id"] = w.next.id
		if w.kind.suffix == vpcPeeringResourceSuffix {
			body["remoteVpc"] = anotherRemoteVPC
		}
		w.p.must(http.MethodDelete, path, nil)
		w.p.await(path, "")
		w.p.must(http.MethodPost, w.p.posted.path, body)
		if w.cell.Kind.Settles {
			w.p.await(path, settledState)
		}
		if w.next.uid = w.uidUnder(w.next.id); w.next.uid == "" {
			w.t.Fatal("setup: nothing has the name")
		}
	}},
	{"it has another token", ownership.TokenProof, func(k ownership.Kind) bool { return k.Tagged }, func(w *renamedWorld) {
		w.p.showAs(w.next.uid, func(o map[string]any) { o["tags"] = map[string]any{createTokenTag(): foreignToken} })
	}},
	{"it failed", ownership.UIDProof, func(k ownership.Kind) bool { return k.Settles }, func(w *renamedWorld) {
		w.p.showAs(w.next.uid, func(o map[string]any) { o["state"] = failedState })
	}},
}

func TestAReplacementStopsWhenTheOtherObjectChanged(t *testing.T) {
	t.Parallel()
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, changed := range changesAfterThePlan {
		for _, kind := range ownership.Kinds() {
			if !kind.Creates || kind.Name == ownership.Webhook || !changed.kinds(kind) {
				continue
			}
			n++
			at := n
			t.Run(changed.name+"/"+kind.Name, func(t *testing.T) {
				t.Parallel()
				w := newRenamedWorld(t, ownership.Replacement{
					Kind: kind, Row: ownership.ReadyRow, Order: ownership.DeleteFirst, There: ownership.Ready,
					Proof: changed.proof, Command: ownership.Apply,
				}, at, api)
				w.between = func() { changed.change(w) }
				done := w.keepsItsOwn()
				containsAll(t, "the plan's warnings", strings.Join(done.planWarns, "\n"), "It then takes over")
				containsAll(t, "the apply", strings.Join(done.applyErrs, "\n"), "changed after the plan")
			})
		}
	}
}

// The other object can still be there when the delete half looks, with its
// delete under way. Its name is free after that, so the replacement waits.
func TestAReplacementWaitsForTheOtherObjectToGo(t *testing.T) {
	t.Parallel()
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	for n, kind := range ownership.Kinds() {
		if !kind.Creates || kind.Name == ownership.Webhook {
			continue
		}
		t.Run(kind.Name, func(t *testing.T) {
			t.Parallel()
			w := newRenamedWorld(t, ownership.Replacement{
				Kind: kind, Row: ownership.ReadyRow, Order: ownership.DeleteFirst, There: ownership.Ready,
				Proof: ownership.NoProof, Command: ownership.Apply,
			}, n+1, api)
			reads := w.goesAwayDuringTheApply()
			done := w.run()
			if got, want := w.ended(done), (ownership.ReplacementEnd{
				Exit: ownership.Succeeds, Sent: "delete, create", Row: ownership.Bound, Own: ownership.Gone,
			}); got != want {
				t.Errorf("got %+v, want %+v\nplan %q %q\napply %q", got, want, done.planErrs, done.planWarns, done.applyErrs)
			}
			if reads.Load() < readsWhileDeleting {
				t.Errorf("the apply read the other object %d times, so it never waited", reads.Load())
			}
		})
	}
}

const readsWhileDeleting = 3

// goesAwayDuringTheApply shows the other object as deleting from the end of the
// plan on, and deletes it at a later read of the apply.
func (w *renamedWorld) goesAwayDuringTheApply() *atomic.Int32 {
	w.t.Helper()
	path := w.kind.collection + "/" + w.next.id
	reads, state := &atomic.Int32{}, "state"
	if w.cell.Kind.Name == ownership.Project {
		state = "status"
	}
	w.between = func() {
		w.p.showAs(w.next.uid, func(o map[string]any) { o[state] = stateDeleting })
		w.p.gate = func(asked string) {
			if asked == path && reads.Add(1) == readsWhileDeleting {
				w.p.must(http.MethodDelete, path, nil)
				w.p.await(path, "")
			}
		}
	}
	return reads
}

// The platform allows one peering in each direction, so one with a third name
// is in the way too.
func TestAReplacementStopsForAPeeringInTheSameDirection(t *testing.T) {
	t.Parallel()
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	for n, row := range []ownership.Row{ownership.ReadyRow, ownership.TaintedRow} {
		t.Run(string(row), func(t *testing.T) {
			t.Parallel()
			w := newRenamedWorld(t, ownership.Replacement{
				Kind: kindNamed(t, ownership.VPCPeering), Row: row, Order: ownership.DeleteFirst, There: ownership.Absent,
				Proof: ownership.NoProof, Command: ownership.Apply,
			}, n+1, api)
			body := maps.Clone(w.p.posted.body)
			delete(body, "tags")
			body["id"], body["remoteVpc"] = w.id+"-third", anotherRemoteVPC
			w.p.must(http.MethodPost, w.p.posted.path, body)
			done := w.keepsItsOwn()
			checkConflict := func(when string, messages []string) {
				detail := strings.Join(messages, "\n")
				containsAll(t, when, detail, w.id+"-third", "Restore this resource's previous peering settings")
				if adoptLines.MatchString(detail) {
					t.Errorf("%s suggests taking over the peering in the way: %s", when, detail)
				}
			}
			checkConflict("the apply", done.applyErrs)
			if row == ownership.ReadyRow {
				w.warnsOfTheRefusal(done)
				// The create half warns too. It can't know that it replaces something,
				// so it names both ways out.
				checkConflict("the plan", slices.DeleteFunc(slices.Clone(done.planWarns), func(said string) bool { return !strings.Contains(said, "Apply refuses that") }))
			}
		})
	}
}

// A replacement without `id` and `create_token` makes an object with a new name.
// What the new object needs is still checked before the old one is deleted.
func TestAReplacementWithoutAName(t *testing.T) {
	t.Parallel()
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for name, tc := range map[string]struct {
		kind   string
		change map[string]any
		keeps  string // what the refusal says
	}{
		"network":                     {kind: ownership.Network, change: map[string]any{"evpn": map[string]any{"service_type": "l2vpn", "vlan_id": "auto"}}},
		"subnet":                      {kind: ownership.Subnet, change: map[string]any{"prefix_length": 25}},
		"file store":                  {kind: ownership.FileStore, change: map[string]any{"share_type": "high-speed"}},
		"missing share type":          {kind: ownership.FileStore, change: map[string]any{"share_type": "another"}, keeps: "another"},
		"subnet of a missing network": {kind: ownership.Subnet, change: map[string]any{"network": "not-there"}, keeps: "not-there"},
	} {
		n++
		at := n
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newRenamedWorld(t, ownership.Replacement{
				Kind: kindNamed(t, tc.kind), Row: ownership.ReadyRow, Order: ownership.DeleteFirst, There: ownership.Absent,
				Proof: ownership.NoProof, Command: ownership.Apply,
			}, at, api)
			delete(w.config, "id")
			maps.Copy(w.config, tc.change)
			if tc.keeps != "" {
				done := w.keepsItsOwn()
				w.warnsOfTheRefusal(done)
				containsAll(t, "the apply", strings.Join(done.applyErrs, "\n"), tc.keeps)
				return
			}
			old := w.at
			done := w.apply()
			if done.failed() || done.row == nil || w.sent() != "delete, create" {
				t.Fatalf("want a delete and a create, sent %q: %q %q", w.sent(), done.planErrs, done.applyErrs)
			}
			if id := rowText(t, done.row, "id"); id == old || !strings.HasPrefix(id, "tf-") {
				t.Errorf("the new object has the ID %q after %q", id, old)
			}
		})
	}
}

// TestAPlanThatCannotCompareLeavesNoUID checks that planning can't approve
// adoption when the provider can't compare the destination object.
func TestAPlanThatCannotCompareLeavesNoUID(t *testing.T) {
	t.Parallel()
	view := comparing(nameView{kind: nameNetwork}, networkStates, comparison[networkView]{
		refuses: func(context.Context, *plannedCreate, plannedID, *networkView) diag.Diagnostics {
			t.Error("compared an object it doesn't have")
			return nil
		},
		settings: func(context.Context, plannedID, *networkView, bool) (any, error) {
			t.Error("took settings from an object it doesn't have")
			return nil, nil
		},
	})
	resp := resource.ModifyPlanResponse{Plan: tfsdk.Plan{
		Schema: schema.Schema{}, Raw: tftypes.NewValue(tftypes.Object{}, map[string]tftypes.Value{}),
	}}
	live := createLookup{found: true, uid: foreignUID, state: settledState}
	mark := replacementMark{ID: "next"}
	view.judge(t.Context(), &mark, resource.ModifyPlanRequest{}, &resp,
		seenCreate{key: createKey{id: mark.ID, adoptUID: foreignUID}, live: live}, true)
	if !mark.Refused.none() || mark.describes(live) {
		t.Errorf("the mark %+v vouches for an object nobody compared", mark)
	}
}

// onEachCLI is the binary of a CLI test and the fake its cases share.
func onEachCLI(t *testing.T) (cli string, api *fake.Transport) {
	t.Helper()
	cli = os.Getenv("TF_ACC_TERRAFORM_PATH")
	if os.Getenv("TF_ACC") == "" || cli == "" {
		t.Skip("set TF_ACC and TF_ACC_TERRAFORM_PATH to run cases on the CLI")
	}
	// The plugin server logs every request to stderr otherwise.
	t.Setenv("TF_LOG_SDK_PROTO", "off")
	t.Setenv("TF_LOG_SDK_FRAMEWORK", "off")
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	return cli, api
}

// TestAccOwnership_ReplacementOnTheCLI runs every kind in both orders on the
// CLI. Only there does a create_before_destroy replacement show what its delete
// half gets from the plan.
func TestAccOwnership_ReplacementOnTheCLI(t *testing.T) {
	cli, api := onEachCLI(t)
	proofs := []ownership.Proof{ownership.NoProof, ownership.UIDProof, ownership.OwnedByPlatform}
	for n, r := range ownership.Replacements() {
		if r.Late || r.There == ownership.Unreadable || r.There == ownership.Deleting || !slices.Contains(proofs, r.Proof) {
			continue
		}
		t.Run(r.Name(), func(t *testing.T) {
			t.Parallel()
			w := newRenamedWorld(t, r, n, api)
			w.cli = cli
			w.check()
		})
	}
}

// refusedReplacement is a row whose replacement was refused because of another
// object under the new name. The refusal leaves the plan's mark in the row.
func refusedReplacement(t *testing.T, kind ownership.Kind, n int, api *fake.Transport, cli string) *renamedWorld {
	t.Helper()
	w := newRenamedWorld(t, ownership.Replacement{
		Kind: kind, Row: ownership.ReadyRow, Order: ownership.DeleteFirst, There: ownership.Ready,
		Proof: ownership.NoProof, Command: ownership.Apply,
	}, n, api)
	w.cli = cli
	done := w.run()
	if len(done.applyErrs) == 0 || w.sent() != "" || done.row == nil {
		t.Fatalf("setup: the replacement wasn't refused: %q, sent %q", done.applyErrs, w.sent())
	}
	if !strings.Contains(string(done.row.private), fmt.Sprintf("%q", replacementKey.name)) {
		t.Fatalf("setup: the row has no mark, so nothing here can trip over it: %s", done.row.private)
	}
	w.row = done.row
	return w
}

// afterARefusal are the commands that have to work after a refused replacement.
var afterARefusal = []struct {
	name string
	then func(w *renamedWorld)
}{
	{"destroy", (*renamedWorld).destroys},
	{"destroy without a refresh", func(w *renamedWorld) {
		w.skipRefresh = true
		w.destroys()
	}},
	{"apply once the name is free", (*renamedWorld).replacesAtLast},
}

func (w *renamedWorld) replacesAtLast() {
	w.t.Helper()
	path := w.kind.collection + "/" + w.next.id
	w.p.must(http.MethodDelete, path, nil)
	w.p.await(path, "")
	w.p.forget()
	done := w.run()
	if got, want := w.ended(done), (ownership.ReplacementEnd{
		Exit: ownership.Succeeds, Sent: "delete, create", Row: ownership.Bound, Own: ownership.Gone,
	}); got != want {
		w.t.Errorf("got %+v, want %+v: %q %q", got, want, done.planErrs, done.applyErrs)
	}
}

func (w *renamedWorld) destroys() {
	w.t.Helper()
	w.cell.Command = ownership.Destroy
	done := w.run()
	if done.failed() || done.row != nil || w.sent() != "delete" {
		w.t.Errorf("the destroy left a row (%t) or sent %q: %q %q", done.row != nil, w.sent(), done.planErrs, done.applyErrs)
	}
	if w.uidUnder(w.own.id) == w.own.uid || w.uidUnder(w.next.id) != w.next.uid {
		w.t.Error("the destroy deleted the wrong object")
	}
}

func eachAfterARefusal(t *testing.T, api *fake.Transport, cli string) {
	t.Helper()
	n := 0
	for _, kind := range ownership.Kinds() {
		if !kind.Creates || kind.Name == ownership.Webhook {
			continue
		}
		for _, after := range afterARefusal {
			n++
			at := n
			t.Run(kind.Name+"/"+after.name, func(t *testing.T) {
				t.Parallel()
				after.then(refusedReplacement(t, kind, at, api, cli))
			})
		}
	}
}

func TestAfterARefusedReplacement(t *testing.T) {
	t.Parallel()
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	eachAfterARefusal(t, api, "")
}

// TestAccOwnership_AfterARefusedReplacement compares the model's state with
// the row the CLI retains after a failed delete.
func TestAccOwnership_AfterARefusedReplacement(t *testing.T) {
	cli, api := onEachCLI(t)
	eachAfterARefusal(t, api, cli)
}

// platformsRow is an imported row for an object created by the platform. The
// configuration still matches the object.
func platformsRow(t *testing.T, kind ownership.Kind, row ownership.Row, command ownership.Command, n int, api *fake.Transport) *ownedWorld {
	t.Helper()
	w := newOwnedWorld(t, ownership.Cell{
		Kind: kind, Row: row, Live: ownership.Ready, Proof: ownership.NoProof, Command: command,
	}, n, api)
	w.seed()
	w.p.showAs(w.uid, w.platformMade)
	refreshed := w.core().refreshOnly(w.row)
	if refreshed.failed() || refreshed.row == nil {
		t.Fatalf("setup: the refresh left no row: %v", refreshed.planErrs)
	}
	w.row = refreshed.row
	w.config = maps.Clone(w.config)
	if _, guarded := w.core().start().obj.AttributeTypes[allowReplaceAttribute]; guarded {
		w.config[allowReplaceAttribute] = true
	}
	return w
}

// platformsCase is one way to a replacement of an object the platform made.
type platformsCase struct {
	name string
	row  ownership.Row
	// unnamed leaves `id` out of the configuration.
	unnamed bool
	order   ownership.Order
}

func platformsCases() []platformsCase {
	var out []platformsCase
	for _, order := range []ownership.Order{ownership.DeleteFirst, ownership.CreateFirst} {
		for _, row := range []ownership.Row{ownership.ReadyRow, ownership.TaintedRow} {
			for _, unnamed := range []bool{false, true} {
				name := fmt.Sprintf("%s/%s", row, order)
				if unnamed {
					name += "/without an id"
				}
				out = append(out, platformsCase{name, row, unnamed, order})
			}
		}
	}
	return out
}

func (c platformsCase) world(t *testing.T, kind ownership.Kind, command ownership.Command, n int, api *fake.Transport) *ownedWorld {
	t.Helper()
	w := platformsRow(t, kind, c.row, command, n, api)
	w.replace, w.createFirst = command == ownership.Apply, c.order == ownership.CreateFirst
	if c.unnamed {
		delete(w.config, "id")
	}
	return w
}

// keepsThePlatformsRow checks that the replacement sent no writes, kept the
// row, and reported platform ownership.
func (w *ownedWorld) keepsThePlatformsRow() {
	w.t.Helper()
	done := w.run()
	if len(done.planErrs) > 0 {
		w.t.Errorf("the plan failed, which also stops a destroy: %q", done.planErrs)
	}
	if done.row == nil || w.boundTo(done.row) != w.uid {
		w.t.Errorf("the row is gone: %q %q", done.applyErrs, done.applyWarn)
	}
	if sent := w.sent(); sent != "" {
		w.t.Errorf("the apply sent %q", sent)
	}
	if said := strings.Join(done.applyErrs, "\n"); !strings.Contains(said, "owned by the platform") {
		w.t.Errorf("the apply doesn't say why it refused: %q", done.applyErrs)
	}
}

// replacesBesideThePlatforms checks a replacement that creates first, under a
// name the provider makes up. The new object is the tenant's own. The platform's
// object gets no write, and its row goes with a warning.
func (w *ownedWorld) replacesBesideThePlatforms() {
	w.t.Helper()
	done := w.run()
	if done.failed() || done.row == nil || w.sent() != "create" {
		w.t.Fatalf("want one create and nothing else, sent %q: %q %q", w.sent(), done.planErrs, done.applyErrs)
	}
	if id := rowText(w.t, done.row, "id"); id == w.at || !strings.HasPrefix(id, "tf-") {
		w.t.Errorf("the new object has the ID %q beside %q", id, w.at)
	}
	if said := strings.Join(done.applyWarn, "\n"); !strings.Contains(said, "Stopped tracking a platform-owned object") {
		w.t.Errorf("the apply doesn't say what happened to the platform's object: %q", said)
	}
	w.keeps(w.uid)
}

// TestTheFailedSubnetOfAClusterIsNotReplaced checks that a failed create
// doesn't trigger automatic replacement of a platform-owned subnet. The tenant
// can't replace it, and rejecting the plan would also block
// `terraform destroy`.
func TestTheFailedSubnetOfAClusterIsNotReplaced(t *testing.T) {
	t.Parallel()
	w := start(t, ownership.Subnet, ownership.UnfinishedRow, ownership.FailedCreate, ownership.NoProof)
	uid := w.uid
	w.p.showAs(uid, w.platformMade)
	w.row = w.core().refreshOnly(w.row).row
	for range 2 {
		done := w.step()
		if len(done.planErrs) > 0 || done.action == coreReplace || w.sent() != "" {
			t.Fatalf("the apply plans %q and sends %q: %q", done.action, w.sent(), done.planErrs)
		}
		w.keeps(uid)
	}
	if done := w.core().destroy(t.Context(), w.row); done.failed() || w.sent() != "" {
		t.Errorf("the destroy sent %q: %q %q", w.sent(), done.planErrs, done.applyErrs)
	}
	w.keeps(uid)
}

// TestAReplacementKeepsThePlatformsObject covers `-replace`, which a first plan
// can't see, and a row that somebody tainted.
func TestAReplacementKeepsThePlatformsObject(t *testing.T) {
	t.Parallel()
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, kind := range ownership.Kinds() {
		for _, c := range platformsCases() {
			n++
			at := n
			if !kind.PlatformOwned || c.order != ownership.DeleteFirst {
				continue
			}
			t.Run(kind.Name+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				c.world(t, kind, ownership.Apply, at, api).keepsThePlatformsRow()
			})
		}
	}
}

// TestAccOwnership_ThePlatformsObjectOnTheCLI checks the same case on the CLI.
// With `replace_triggered_by`, the plan before destroy can also request
// replacement. Rejecting that plan would block destroy.
func TestAccOwnership_ThePlatformsObjectOnTheCLI(t *testing.T) {
	cli, api := onEachCLI(t)
	n := 0
	for _, kind := range ownership.Kinds() {
		if !kind.PlatformOwned {
			continue
		}
		for _, c := range platformsCases() {
			n += 2
			at := n
			t.Run(kind.Name+"/"+c.name+"/replace", func(t *testing.T) {
				t.Parallel()
				w := c.world(t, kind, ownership.Apply, at, api)
				w.cli = cli
				if c.unnamed && c.order == ownership.CreateFirst {
					w.replacesBesideThePlatforms()
					return
				}
				w.keepsThePlatformsRow()
			})
			t.Run(kind.Name+"/"+c.name+"/destroy", func(t *testing.T) {
				t.Parallel()
				w := c.world(t, kind, ownership.Destroy, at+1, api)
				w.cli, w.triggered = cli, true
				if done := w.run(); done.failed() || done.row != nil || w.sent() != "" {
					t.Errorf("the destroy left a row (%t) or sent %q: %q %q", done.row != nil, w.sent(), done.planErrs, done.applyErrs)
				}
			})
		}
	}
}

func TestPeeringReplacementDirectionRefusalDoesNotOfferAdoption(t *testing.T) {
	target := clusterTarget{region: "test", project: "test"}
	remote := "/v1/regions/test/projects/test/networking/vpcs/far"
	wire := retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || !strings.HasSuffix(req.URL.Path, "/peerings") {
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
		}
		reply := httptest.NewRecorder()
		body := map[string]any{"id": "already-there", "uid": identityHeld, "state": settledState, "remoteVpc": remote,
			"tags": map[string]string{createTokenTag(): "other-owner"}}
		writeTestJSON(t, reply, http.StatusOK, map[string]any{"peerings": []any{body}})
		return reply.Result(), nil
	})
	r := withMeta(&vpcPeeringResource{}, resendMetaWithTransport(t, "https://example.test", wire))
	next := plannedID{kind: vpcPeeringResourceSuffix, region: target.region, project: target.project, parent: "near", id: "next"}
	own := next
	own.id = "ours"
	refusal, err := r.sameDirection(t.Context(), next, own, remote)
	if err != nil || refusal.none() {
		t.Fatalf("did not find the blocking peering: %+v, %v", refusal, err)
	}
	containsAll(t, "the refusal", refusal.Detail, "Restore this resource's previous peering settings")
	if strings.Contains(refusal.Detail, "adopt_uid") {
		t.Errorf("the refusal suggests adopting the blocking peering: %s", refusal.Detail)
	}
}

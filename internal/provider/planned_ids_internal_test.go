package provider

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	sdk "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
)

// TestPlannedIDsTellAReplacementFromASecondAddress checks how the provider
// distinguishes a replacement from a second address requesting the same ID.
// Terraform omits the address from plan calls.
func TestPlannedIDsTellAReplacementFromASecondAddress(t *testing.T) {
	t.Parallel()
	const old, deposed = "uid-old", "uid-deposed"
	id := plannedID{kind: networkResourceSuffix, region: "r", project: "p", id: "n1"}
	keeps := func(p *plannedIDs) bool { return p.row(id, old, "", true) == sharedID }
	drops := func(uid string) func(*plannedIDs) bool {
		return func(p *plannedIDs) bool {
			_, conflict := p.drop(uid, "", 0)
			return conflict == sharedID
		}
	}
	creates := func(replaced string) func(*plannedIDs) bool {
		return func(p *plannedIDs) bool { return p.create(id, replaced) }
	}
	for name, tc := range map[string]struct {
		steps  []func(*plannedIDs) bool
		shared bool
	}{
		"kept row":                               {steps: []func(*plannedIDs) bool{keeps}},
		"tainted row":                            {steps: []func(*plannedIDs) bool{creates("")}},
		"tainted row beside a deposed copy":      {steps: []func(*plannedIDs) bool{drops(deposed), creates("")}},
		"row that goes and a create":             {steps: []func(*plannedIDs) bool{drops(old), creates("")}},
		"replacement that keeps the ID":          {steps: []func(*plannedIDs) bool{keeps, creates(old)}},
		"second address after the kept row":      {steps: []func(*plannedIDs) bool{keeps, creates("")}, shared: true},
		"second address before the kept row":     {steps: []func(*plannedIDs) bool{creates(""), keeps}, shared: true},
		"two creates":                            {steps: []func(*plannedIDs) bool{creates(""), creates("")}, shared: true},
		"second address beside a replaced row":   {steps: []func(*plannedIDs) bool{keeps, creates(old), creates("")}, shared: true},
		"replacement of a row nobody planned":    {steps: []func(*plannedIDs) bool{creates(old)}},
		"second address beside a deposed object": {steps: []func(*plannedIDs) bool{drops(deposed), creates(""), creates("")}, shared: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var plans plannedIDs
			var shared bool
			for _, step := range tc.steps {
				shared = step(&plans)
			}
			if shared != tc.shared {
				t.Errorf("shared = %t, want %t", shared, tc.shared)
			}
			for _, other := range []plannedID{
				{kind: subnetResourceSuffix, region: "r", project: "p", id: id.id},
				{kind: id.kind, region: "r", project: "other", id: id.id},
				{kind: id.kind, region: "other", project: "p", id: id.id},
				{kind: id.kind, region: "r", project: "p", parent: "n2", id: id.id},
				{kind: id.kind, region: "r", project: "p", id: "n2"},
			} {
				if plans.create(other, "") {
					t.Errorf("a plan of %+v counted against %+v", id, other)
				}
			}
		})
	}
}

// Terraform plans the rows of one object in any order, with or without a refresh
// first. The delete of one may only go out if no other row keeps the object.
func TestPlannedRowsDecideWhoLeavesTheObject(t *testing.T) {
	t.Parallel()
	const uid, older, later = "uid-one", "20260101", "20260102"
	id := plannedID{kind: networkResourceSuffix, region: "r", project: "p", id: "n1"}
	type step struct {
		does     string
		mark     string
		recorded int
		leave    int
		conflict rowConflict
	}
	for name, steps := range map[string][]step{
		"the only row": {{does: "read"}, {does: "drop"}},
		"the old row, then the row that took over": {{does: "read"}, {does: "read", mark: later},
			{does: "drop", recorded: 1, leave: 1, conflict: objectStays}, {does: "keep", mark: later}},
		"the row that took over, then the old row": {{does: "read"}, {does: "read", mark: later},
			{does: "keep", mark: later}, {does: "drop", recorded: 1, leave: 1, conflict: objectStays}},
		"an old row that took over itself once": {{does: "read", mark: older}, {does: "read", mark: later},
			{does: "drop", mark: older, recorded: 1, leave: 1, conflict: objectStays}},
		"a refresh that saw the later row too late": {{does: "read"}, {does: "read", mark: later},
			{does: "drop", leave: 1}, {does: "keep", mark: later, conflict: objectGoes}},
		"no refresh, the old row first":  {{does: "drop"}, {does: "keep", mark: later, conflict: objectGoes}},
		"no refresh, the old row last":   {{does: "keep", mark: later}, {does: "drop", leave: 1, conflict: objectGoes}},
		"planned again while it applies": {{does: "drop", recorded: 1, leave: 1}},
		"the later row goes and the old one stays": {{does: "read"}, {does: "read", mark: later},
			{does: "drop", mark: later, leave: 1}, {does: "keep"}},
		"the later row goes before the old one is read": {{does: "read", mark: later}, {does: "drop", mark: later},
			{does: "read"}, {does: "keep", conflict: laterRowGoes}},
		"no refresh, the later row goes first": {{does: "drop", mark: later}, {does: "keep", conflict: laterRowGoes}},
		"two imports, the delete comes before the second read": {{does: "read"}, {does: "drop"},
			{does: "read"}, {does: "keep", conflict: objectGoes}},
		"the later row goes and the old one changes ID": {{does: "read", mark: later}, {does: "drop", mark: later},
			{does: "read"}, {does: "replace", conflict: objectGoes}},
		"both go, the later one first": {{does: "read"}, {does: "read", mark: later},
			{does: "drop", mark: later, leave: 1}, {does: "drop", recorded: 1, leave: 1}},
		"both go, the old one first": {{does: "read"}, {does: "read", mark: later},
			{does: "drop", recorded: 1, leave: 1, conflict: objectStays}, {does: "drop", mark: later, leave: 1}},
		"both go without a refresh":   {{does: "drop"}, {does: "drop", mark: later, leave: 1}},
		"two imports, one goes":       {{does: "read"}, {does: "read"}, {does: "drop", leave: 1}, {does: "keep"}},
		"two imports, one stays":      {{does: "read"}, {does: "read"}, {does: "keep"}, {does: "drop", leave: 1}},
		"two imports stay":            {{does: "read"}, {does: "read"}, {does: "keep"}, {does: "keep", conflict: twoRowsSame}},
		"two rows, the first changes": {{does: "change"}, {does: "keep", conflict: twoRowsStay}},
		"two rows, the last changes":  {{does: "keep"}, {does: "change", conflict: twoRowsStay}},
		"three rows, the last goes": {{does: "keep"}, {does: "keep", conflict: twoRowsSame},
			{does: "drop", leave: 2, conflict: twoRowsStay}},
		"replacement before the retained row": {{does: "replace"}, {does: "create"},
			{does: "keep", conflict: twoRowsStay}},
		"retained row before the replacement":   {{does: "keep"}, {does: "replace", conflict: twoRowsStay}},
		"replacement before the deposed delete": {{does: "replace", mark: later}, {does: "create"}, {does: "drop"}},
		"deposed delete before the replacement": {{does: "read"}, {does: "read", mark: later},
			{does: "drop", recorded: 1, leave: 1, conflict: objectStays}, {does: "replace", mark: later}, {does: "create"}},
		"a third row that the first delete didn't know": {{does: "read"}, {does: "read"}, {does: "drop", leave: 1},
			{does: "read"}, {does: "keep", conflict: objectGoes}},
		"a third row that the refresh didn't know": {{does: "read"}, {does: "read", mark: older}, {does: "read", mark: later},
			{does: "keep", mark: later}, {does: "drop", recorded: 1, leave: 2, conflict: objectGoes}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var plans plannedIDs
			for i, s := range steps {
				var leave int
				var conflict rowConflict
				switch s.does {
				case "read":
					plans.read(uid, s.mark)
				case "keep", "change", "replace":
					conflict = plans.row(id, uid, s.mark, s.does != "replace")
					if _, settled := plans.settle(uid, s.does != "keep"); settled != noConflict {
						conflict = settled
					}
				case "create":
					next := id
					next.id = "n2"
					if plans.create(next, uid) {
						t.Errorf("step %d: the create shares its ID", i)
					}
				case "drop":
					leave, conflict = plans.drop(uid, s.mark, s.recorded)
				}
				if leave != s.leave || conflict != s.conflict {
					t.Errorf("step %d, %s: leave = %d and conflict = %d, want %d and %d", i, s.does, leave, conflict, s.leave, s.conflict)
				}
			}
		})
	}
}

// Terraform can plan both rows of an object at once. Only the plan that ends last
// knows that neither changes, and a late change in either one refuses the plan.
func TestRowsPlannedAtOnce(t *testing.T) {
	t.Parallel()
	const uid = "uid-one"
	id := plannedID{kind: networkResourceSuffix, region: "r", project: "p", id: "n1"}
	for name, tc := range map[string]struct {
		changes [2]bool
		want    [2]rowConflict
	}{
		"neither changes":   {want: [2]rowConflict{noConflict, twoRowsSame}},
		"the first changes": {changes: [2]bool{true, false}, want: [2]rowConflict{twoRowsStay, twoRowsStay}},
		"the last changes":  {changes: [2]bool{false, true}, want: [2]rowConflict{noConflict, twoRowsStay}},
	} {
		var plans plannedIDs
		for range 2 {
			if got := plans.row(id, uid, "", true); got != noConflict {
				t.Errorf("%s: row = %d before the plan is final", name, got)
			}
		}
		for i, changed := range tc.changes {
			if _, got := plans.settle(uid, changed); got != tc.want[i] {
				t.Errorf("%s: plan %d = %d, want %d", name, i, got, tc.want[i])
			}
		}
	}
}

// An earlier apply kept the old row of an object that was moving. A plan that
// deletes that row again is refused if another address keeps or creates the ID,
// whichever Terraform plans first. Without such an address, the delete goes out.
func TestPlansOfARowThatWasMoving(t *testing.T) {
	t.Parallel()
	const old, now = "uid-one", "uid-two"
	one := plannedID{kind: networkResourceSuffix, region: "r", project: "p", id: "n1"}
	two := plannedID{kind: networkResourceSuffix, region: "r", project: "p", id: "n2"}
	refuses := func(_ plannedID, again bool) bool { return again }
	type step func(p *plannedIDs) bool
	creates := func(id plannedID, replaced string) step {
		return func(p *plannedIDs) bool {
			p.create(id, replaced)
			return refuses(p.movesAgain(id, replaced))
		}
	}
	drops := func(p *plannedIDs) bool {
		p.stopped(old)
		_, conflict := p.drop(old, "", 0)
		return p.givesUp(one) || conflict == movingRowGoes
	}
	keeps := func(p *plannedIDs) bool { return p.row(one, old, "20260102", true) == movingRowGoes }
	replaces := func(p *plannedIDs) bool {
		p.stopped(old)
		return p.row(one, old, "", false) == movingRowGoes
	}
	for name, tc := range map[string]struct {
		steps   []step
		refused bool
	}{
		"rename, the delete first":            {steps: []step{drops, creates(one, "")}, refused: true},
		"rename, the create first":            {steps: []step{creates(one, ""), drops}, refused: true},
		"shifted list, the vacated row first": {steps: []step{replaces, creates(two, old), creates(one, "")}, refused: true},
		"shifted list, the create first":      {steps: []step{creates(one, ""), replaces, creates(two, old)}, refused: true},
		"both rows, the old one first":        {steps: []step{drops, keeps}, refused: true},
		"only the delete":                     {steps: []step{drops}},
		"another ID beside it":                {steps: []step{creates(two, ""), drops}},
		"replaced under the same ID":          {steps: []step{replaces, creates(one, old)}},
		"replaced under a new ID":             {steps: []step{replaces, creates(two, old)}},
		"kept":                                {steps: []step{func(p *plannedIDs) bool { p.stopped(old); return false }, keeps, creates(two, now)}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var plans plannedIDs
			refused := false
			for _, step := range tc.steps {
				refused = step(&plans) || refused
			}
			if refused != tc.refused {
				t.Errorf("refused: %t, want %t", refused, tc.refused)
			}
		})
	}
}

// Every kind with an ID refuses a second create of it in one plan. The next
// plan configures the provider again, and starts with nothing planned.
func TestTwoAddressesCannotCreateOneID(t *testing.T) {
	t.Parallel()
	project := map[string]tftypes.Value{"id": str("p1"), "organization_id": str("org-ml"), "region": str("test")}
	kinds := pendingKinds()
	kinds[nameProject] = pendingKind{build: func(m *Meta) resource.Resource { return withMeta(&projectResource{}, m) },
		plan: func(*testing.T, resource.Resource) map[string]tftypes.Value { return project }}
	for name, suffix := range map[string]string{
		"cluster": clusterResourceSuffix, "instance group": instanceGroupResourceSuffix, "file store": fileStoreResourceSuffix,
		"network": networkResourceSuffix, "subnet": subnetResourceSuffix, "security group": securityGroupResourceSuffix,
		"VPC peering": vpcPeeringResourceSuffix, nameProject: projectResourceSuffix,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			kind := kinds[name]
			platform := &slowPlatform{t: t, id: "c1", body: map[string]any{}}
			run := newProtocolRun(t, platform.serve().URL, suffix, kind.plan(t, kind.build(&Meta{})), nil)
			null := tftypes.NewValue(run.obj, nil)
			run.plan(null, nil)
			_, errs := run.tryPlanBeside(null, nil)
			if !strings.Contains(strings.Join(errs, "\n"), "Two addresses use the same ID") {
				t.Errorf("a second create of the ID gave %v, want a refusal", errs)
			}
			run.plan(null, nil)
		})
	}
}

// TestExplicitIDPlansTellAReplacementFromASecondAddress checks how private
// data distinguishes a replacement from a second address. Terraform plans a
// replacement twice and only the second call carries the evidence. Without a
// UID, the provider can't identify the row.
func TestExplicitIDPlansTellAReplacementFromASecondAddress(t *testing.T) {
	t.Parallel()
	platform := hardwarePlatform(t, "cluster")
	platform.createState = settledState
	k := pendingKinds()["cluster"]
	set := k.plan(t, k.build(&Meta{}))
	maps.Copy(set, map[string]tftypes.Value{createTokenAttribute: str("one-object")})
	run := newProtocolRun(t, platform.serve().URL, clusterResourceSuffix, set, map[string]string{"create": "1s"})
	null := tftypes.NewValue(run.obj, nil)
	made := run.apply(t.Context(), null, run.plan(null, nil))
	if errs := diagnosticErrors(made.diags); len(errs) != 0 {
		t.Fatal(errs)
	}
	var noUID map[string]tftypes.Value
	if err := made.state.As(&noUID); err != nil {
		t.Fatal(err)
	}
	noUID = maps.Clone(noUID)
	noUID["uid"] = tftypes.NewValue(tftypes.String, nil)
	for _, tc := range []struct {
		name    string
		state   tftypes.Value
		private []byte
		refused bool // a create planned without private data
	}{
		{"recorded UID", made.state, made.private, true},
		{"public UID alone", made.state, nil, true},
		{"no UID", tftypes.NewValue(run.obj, noUID), nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kept := run.plan(tc.state, tc.private)
			if tc.refused {
				if _, errs := run.tryPlanBeside(null, kept.private); len(errs) != 0 {
					t.Errorf("the row's own replacement was refused: %v", errs)
				}
				run.plan(tc.state, tc.private)
			}
			_, errs := run.tryPlanBeside(null, nil)
			if got := strings.Contains(strings.Join(errs, "\n"), "Two addresses use the same ID"); got != tc.refused {
				t.Errorf("a create beside the row was refused: %t, want %t: %v", got, tc.refused, errs)
			}
		})
	}
}

// With a derived ID the plan refuses one token at two addresses. The replacement
// of the object at one address keeps its ID.
func TestDerivedIDPlansRefuseOnlyASharedToken(t *testing.T) {
	t.Parallel()
	const token = "one-derived-network"
	id := sdk.DeriveCreateID("elsewhere", "test", networkResourceSuffix, token)
	kind := pendingKinds()["network"]
	config := kind.plan(t, kind.build(&Meta{}))
	delete(config, "id")
	config[createTokenAttribute] = str(token)
	kind.body["id"], kind.body["uid"] = id, heldDeleteUID
	platform := &slowPlatform{t: t, id: id, body: kind.body, createState: "active"}
	run := newProtocolRun(t, platform.serve().URL, networkResourceSuffix, config, nil)
	null := tftypes.NewValue(run.obj, nil)
	run.plan(null, nil)
	_, errs := run.tryPlanBeside(null, nil)
	containsAll(t, "the refusal of a second create", strings.Join(errs, "\n"), "Duplicate create token for "+ResourceName(networkResourceSuffix),
		`has the same ID, "`+id+`"`, "Make `create_token` unique per instance", "`each.key`", "`count.index`")

	made := run.apply(t.Context(), null, run.plan(null, nil))
	if errs = diagnosticErrors(made.diags); len(errs) != 0 {
		t.Fatal(errs)
	}
	kept := run.plan(made.state, made.private)
	if _, errs = run.tryPlanBeside(null, kept.private); len(errs) != 0 {
		t.Errorf("the replacement was refused: %v", errs)
	}

	run.plan(made.state, made.private)
	_, errs = run.tryPlanBeside(null, nil)
	containsAll(t, "the refusal of a create beside the row", strings.Join(errs, "\n"), "Duplicate create token for ")
}

// Rows that pass their IDs around are found by the one that's planned last,
// whatever the order. A list that only shifts, or a replacement under the same
// ID, isn't an exchange.
func TestPlannedIDsFindAnExchange(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		moves map[string]string // The new ID of each replaced row.
		want  []string
	}{
		"swap":              {moves: map[string]string{"x": "y", "y": "x"}, want: []string{"x", "y"}},
		"rotation":          {moves: map[string]string{"x": "y", "y": "z", "z": "x"}, want: []string{"x", "y", "z"}},
		"swap beside a row": {moves: map[string]string{"x": "y", "y": "x", "z": "w"}, want: []string{"x", "y"}},
		"shift":             {moves: map[string]string{"x": "y", "y": "z"}},
		"into a swap's ID":  {moves: map[string]string{"x": "y", "z": "y"}},
		"same ID":           {moves: map[string]string{"x": "x"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for range 20 { // The map gives the rows in another order each time.
				var plans plannedIDs
				var found []string
				at := func(id string) plannedID { return plannedID{kind: networkResourceSuffix, id: id} }
				for from, to := range tc.moves {
					plans.row(at(from), "uid-"+from, "", from == to)
					plans.create(at(to), "uid-"+from)
					if ids := plans.exchange(at(to)); ids != nil {
						found = nil
						for _, id := range ids {
							found = append(found, id.id)
						}
						slices.Sort(found)
					}
				}
				if !slices.Equal(found, tc.want) {
					t.Fatalf("found %v, want %v", found, tc.want)
				}
			}
		})
	}
}

// Terraform plans a tainted row as a create that doesn't name the row. Every
// address here refreshes its row and is planned next, side by side with the
// others or one after the other, in any order.
func TestPlansFindAnExchangeBesideATaintedRow(t *testing.T) {
	t.Parallel()
	type address struct {
		has, gets string // Its ID in state and in the configuration, or "".
		tainted   bool
	}
	at := func(id string) plannedID { return plannedID{kind: networkResourceSuffix, id: id} }
	plan := func(ctx context.Context, plans *plannedIDs, a address) (refused bool) {
		uid := ""
		if a.has != "" {
			uid = "uid-" + a.has
			plans.read(uid, "")
			plans.refreshed(at(a.has))
			<-time.After(time.Duration(rand.IntN(1000)) * time.Millisecond)
		}
		if a.has != "" && !a.tainted {
			plans.reached(at(a.has))
			if a.gets == "" {
				plans.drop(uid, "", 0)
				return false
			}
			plans.row(at(a.has), uid, "", a.has == a.gets)
			if a.has == a.gets {
				return false
			}
		} else {
			uid = ""
		}
		plans.create(at(a.gets), uid)
		return plans.exchange(at(a.gets)) != nil || plans.awaitExchange(ctx) != nil
	}
	for name, tc := range map[string]struct {
		addresses []address
		refused   bool
	}{
		"swap":                          {[]address{{has: "x", gets: "y", tainted: true}, {has: "y", gets: "x"}}, true},
		"rotation, one tainted":         {[]address{{has: "x", gets: "y", tainted: true}, {has: "y", gets: "z"}, {has: "z", gets: "x"}}, true},
		"rotation, two tainted":         {[]address{{has: "x", gets: "y", tainted: true}, {has: "y", gets: "z", tainted: true}, {has: "z", gets: "x"}}, true},
		"both rows of a swap":           {[]address{{has: "x", gets: "y", tainted: true}, {has: "y", gets: "x", tainted: true}}, false},
		"unchanged IDs":                 {[]address{{has: "x", gets: "x", tainted: true}, {has: "y", gets: "y"}}, false},
		"unchanged beside a new ID":     {[]address{{has: "x", gets: "x", tainted: true}, {has: "y", gets: "z"}, {gets: "y"}}, false},
		"shift":                         {[]address{{has: "x", gets: "y"}, {has: "y", gets: "z"}, {has: "z"}}, false},
		"shift, the first is tainted":   {[]address{{has: "x", gets: "y", tainted: true}, {has: "y", gets: "z"}, {has: "z"}}, false},
		"shift, the second is tainted":  {[]address{{has: "x", gets: "y"}, {has: "y", gets: "z", tainted: true}, {has: "z"}}, false},
		"shift, the last is tainted":    {[]address{{has: "x", gets: "y"}, {has: "y", gets: "z"}, {has: "z", tainted: true}}, false},
		"insert":                        {[]address{{has: "x", gets: "w"}, {has: "y", gets: "x"}, {gets: "y"}}, false},
		"insert, the second is tainted": {[]address{{has: "x", gets: "w"}, {has: "y", gets: "x", tainted: true}, {gets: "y"}}, false},
		"rotation with a rename":        {[]address{{has: "x"}, {has: "y", gets: "x"}, {gets: "y"}}, false},
		// The provider sees the same plans as for a swap beside a new address.
		"insert, the first is tainted": {[]address{{has: "x", gets: "w", tainted: true}, {has: "y", gets: "x"}, {gets: "y"}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for i := range 40 {
				synctest.Test(t, func(t *testing.T) {
					var plans plannedIDs
					var refused atomic.Bool
					var all sync.WaitGroup
					for _, j := range rand.Perm(len(tc.addresses)) {
						// Terraform plans an orphan as a delete, tainted or not.
						a := tc.addresses[j]
						a.tainted = a.tainted && a.gets != ""
						one := func() {
							if plan(t.Context(), &plans, a) {
								refused.Store(true)
							}
						}
						if i%2 == 0 {
							one()
							continue
						}
						all.Go(one)
					}
					all.Wait()
					if refused.Load() != tc.refused {
						t.Fatalf("round %d refused: %t, want %t", i, refused.Load(), tc.refused)
					}
				})
			}
		})
	}
}

// An interrupt ends the wait for the other plans. The plan is refused then.
func TestAwaitExchangeStopsAtAnInterrupt(t *testing.T) {
	t.Parallel()
	at := func(id string) plannedID { return plannedID{kind: networkResourceSuffix, id: id} }
	var plans plannedIDs
	plans.refreshed(at("x"))
	plans.row(at("y"), "uid-y", "", false)
	plans.create(at("x"), "uid-y")
	plans.create(at("y"), "")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	began := time.Now()
	if ids := plans.awaitExchange(ctx); !slices.Equal(ids, []plannedID{at("y"), at("x")}) || time.Since(began) > plansSettle/2 {
		t.Errorf("found %v after %v", ids, time.Since(began))
	}
}

// A row whose plan never comes, as after a failed precondition, refuses one
// create. The others don't wait their turn for the same answer.
func TestAwaitExchangeRefusesOnce(t *testing.T) {
	t.Parallel()
	at := func(id string) plannedID { return plannedID{kind: networkResourceSuffix, id: id} }
	synctest.Test(t, func(t *testing.T) {
		var plans plannedIDs
		plans.refreshed(at("x"))
		plans.row(at("y"), "uid-y", "", false)
		plans.create(at("x"), "uid-y")
		plans.create(at("y"), "")
		var refused atomic.Int32
		var all sync.WaitGroup
		began := time.Now()
		// Two at a time, as with -parallelism=2.
		for worker := range 2 {
			all.Go(func() {
				for i := range 6 {
					plans.create(at(fmt.Sprintf("new-%d-%d", worker, i)), "")
					if plans.awaitExchange(t.Context()) != nil {
						refused.Add(1)
					}
				}
			})
		}
		all.Wait()
		if refused.Load() != 1 || time.Since(began) != plansSettle {
			t.Errorf("%d creates refused after %v, want one after %v", refused.Load(), time.Since(began), plansSettle)
		}
	})
}

// The refresh of every kind with an ID announces the row under the ID that its
// plan checks.
func TestEveryRefreshExpectsAPlan(t *testing.T) {
	t.Parallel()
	for got, want := range map[addressedKind]addressedKind{
		(&networkResource{}).ops().addressed:       projectScoped(networkResourceSuffix),
		(&subnetResource{}).ops().addressed:        nestedUnder(nameNetwork, subnetResourceSuffix),
		(&securityGroupResource{}).ops().addressed: projectScoped(securityGroupResourceSuffix),
		(&vpcPeeringResource{}).ops().addressed:    nestedUnder("vpc", vpcPeeringResourceSuffix),
		(&instanceGroupResource{}).ops().addressed: projectScoped(instanceGroupResourceSuffix),
		(&fileStoreResource{}).ops().addressed:     projectScoped(fileStoreResourceSuffix),
	} {
		if got != want {
			t.Errorf("a refresh expects a plan of %+v, want %+v", got, want)
		}
	}
}

// Rows can exchange scopes under one ID. The refusal then names what differs.
func TestExchangedNamesTellScopesApart(t *testing.T) {
	t.Parallel()
	in := func(region, project, parent, id string) plannedID {
		return plannedID{kind: subnetResourceSuffix, region: region, project: project, parent: parent, id: id}
	}
	for want, ids := range map[string][]plannedID{
		`"x", "y"`:                               {in("r", "p", "", "y"), in("r", "p", "", "x")},
		`"x" in project "p", "x" in project "q"`: {in("r", "q", "", "x"), in("r", "p", "", "x")},
		`"x" in region "r", "x" in region "s"`:   {in("s", "p", "", "x"), in("r", "p", "", "x")},
		`"x" in parent "m" in project "p", "x" in parent "n" in project "q"`: {in("r", "p", "m", "x"), in("r", "q", "n", "x")},
		`"x" in project "p", "x" in project "q", "y"`:                        {in("r", "p", "", "x"), in("r", "q", "", "x"), in("r", "p", "", "y")},
	} {
		if got := exchangedNames(ids); got != want {
			t.Errorf("names %s, want %s", got, want)
		}
	}
}

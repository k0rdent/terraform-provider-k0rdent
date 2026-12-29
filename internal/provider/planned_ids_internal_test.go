package provider

import (
	"maps"
	"strings"
	"testing"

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
	keeps := func(p *plannedIDs) (bool, bool) { return p.row(id, old, "", true) == sharedID, false }
	drops := func(uid string) func(*plannedIDs) (bool, bool) {
		return func(p *plannedIDs) (bool, bool) {
			_, conflict := p.drop(uid, "", 0)
			return conflict == sharedID, false
		}
	}
	creates := func(replaced string) func(*plannedIDs) (bool, bool) {
		return func(p *plannedIDs) (bool, bool) { return p.create(id, replaced) }
	}
	for name, tc := range map[string]struct {
		steps          []func(*plannedIDs) (shared, reused bool)
		shared, reused bool
	}{
		"kept row":                               {steps: []func(*plannedIDs) (bool, bool){keeps}},
		"tainted row":                            {steps: []func(*plannedIDs) (bool, bool){creates("")}},
		"tainted row beside a deposed copy":      {steps: []func(*plannedIDs) (bool, bool){drops(deposed), creates("")}},
		"row that goes and a create":             {steps: []func(*plannedIDs) (bool, bool){drops(old), creates("")}},
		"replacement that keeps the ID":          {steps: []func(*plannedIDs) (bool, bool){keeps, creates(old)}, reused: true},
		"second address after the kept row":      {steps: []func(*plannedIDs) (bool, bool){keeps, creates("")}, shared: true},
		"second address before the kept row":     {steps: []func(*plannedIDs) (bool, bool){creates(""), keeps}, shared: true},
		"two creates":                            {steps: []func(*plannedIDs) (bool, bool){creates(""), creates("")}, shared: true},
		"second address beside a replaced row":   {steps: []func(*plannedIDs) (bool, bool){keeps, creates(old), creates("")}, shared: true},
		"replacement of a row nobody planned":    {steps: []func(*plannedIDs) (bool, bool){creates(old)}},
		"second address beside a deposed object": {steps: []func(*plannedIDs) (bool, bool){drops(deposed), creates(""), creates("")}, shared: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var plans plannedIDs
			var shared, reused bool
			for _, step := range tc.steps {
				shared, reused = step(&plans)
			}
			if shared != tc.shared || reused != tc.reused {
				t.Errorf("shared = %t and reused = %t, want %t and %t", shared, reused, tc.shared, tc.reused)
			}
			for _, other := range []plannedID{
				{kind: subnetResourceSuffix, region: "r", project: "p", id: id.id},
				{kind: id.kind, region: "r", project: "other", id: id.id},
				{kind: id.kind, region: "other", project: "p", id: id.id},
				{kind: id.kind, region: "r", project: "p", parent: "n2", id: id.id},
				{kind: id.kind, region: "r", project: "p", id: "n2"},
			} {
				if shared, _ := plans.create(other, ""); shared {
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
			{does: "drop", recorded: 1, leave: 1}, {does: "keep", mark: later}},
		"the row that took over, then the old row": {{does: "read"}, {does: "read", mark: later},
			{does: "keep", mark: later}, {does: "drop", recorded: 1, leave: 1}},
		"an old row that took over itself once": {{does: "read", mark: older}, {does: "read", mark: later},
			{does: "drop", mark: older, recorded: 1, leave: 1}},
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
		"both go without a refresh": {{does: "drop"}, {does: "drop", mark: later, leave: 1}},
		"two imports, one goes":     {{does: "read"}, {does: "read"}, {does: "drop", leave: 1}, {does: "keep"}},
		"two imports, one stays":    {{does: "read"}, {does: "read"}, {does: "keep"}, {does: "drop", leave: 1}},
		"two imports stay":          {{does: "read"}, {does: "read"}, {does: "keep"}, {does: "keep", conflict: twoRowsStay}},
		"replacement before the retained row": {{does: "replace"}, {does: "create"},
			{does: "keep", conflict: twoRowsStay}},
		"retained row before the replacement":   {{does: "keep"}, {does: "replace", conflict: twoRowsStay}},
		"replacement before the deposed delete": {{does: "replace", mark: later}, {does: "create"}, {does: "drop"}},
		"deposed delete before the replacement": {{does: "read"}, {does: "read", mark: later},
			{does: "drop", recorded: 1, leave: 1}, {does: "replace", mark: later}, {does: "create"}},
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
				case "keep", "replace":
					conflict = plans.row(id, uid, s.mark, s.does == "keep")
				case "create":
					next := id
					next.id = "n2"
					if shared, reused := plans.create(next, uid); shared || reused {
						t.Errorf("step %d, create: shared = %t and reused = %t, want neither", i, shared, reused)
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

// With a derived ID the plan sees both mistakes a token allows: one token at two
// addresses, and a replacement that would find the object it has to replace.
func TestDerivedIDPlansRefuseASharedAndAReusedToken(t *testing.T) {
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
	_, errs = run.tryPlanBeside(null, kept.private)
	containsAll(t, "the refusal of a replacement", strings.Join(errs, "\n"), "The create token derives an ID already held in state")

	run.plan(made.state, made.private)
	_, errs = run.tryPlanBeside(null, nil)
	containsAll(t, "the refusal of a create beside the row", strings.Join(errs, "\n"), "Duplicate create token for ")
}

package ownership

import "slices"

// Exit is how a command ends.
type Exit string

const (
	Succeeds   Exit = "succeeds"
	PlanFails  Exit = "plan fails"
	ApplyFails Exit = "apply fails"
)

// RowAfter is what state holds after a command.
type RowAfter string

const (
	Dropped RowAfter = "none"
	Empty   RowAfter = "empty"
	// Bound is a row with the UID of the object that is there now.
	Bound RowAfter = "bound"
	// Kept is a row that still has its UID, for an object that isn't there.
	Kept RowAfter = "kept"
	// BoundElsewhere is a UID that neither the row nor the platform had.
	BoundElsewhere RowAfter = "bound to an unknown UID"
	// BoundTainted is Bound, and Terraform replaces the object.
	BoundTainted RowAfter = "bound, tainted"
)

// Object is what the platform has under the name after a command.
type Object string

const (
	// Untouched is what was there. An object that was being deleted can be gone.
	Untouched Object = "untouched"
	New       Object = "new"
	Gone      Object = "none"
)

// End is where a cell has to end.
type End struct {
	Exit Exit
	// Sent are the writes of the command, in order.
	Sent   string
	Row    RowAfter
	Object Object
	Says   Words
}

// Words are parts of what the user has to see, "" for nothing in particular.
type Words struct {
	// Plan is in a warning of the plan.
	Plan string
	// Apply is in an error or a warning of the apply.
	Apply string
}

var quiet Words

func atPlan(text string) Words { return Words{Plan: text} }

// both warns at plan of what apply then refuses, so a destroy plan still works.
func both(text string) Words { return Words{text, text} }

// Rules of the design. An end that no rule decides has none.
const (
	noRule       = 0
	nameRule     = 1
	uidRule      = 2
	proofRule    = 3
	takeoverRule = 4
	stoppedRule  = 5
	failedRule   = 6
	adoptRule    = 7
	planRule     = 8
)

type ending struct {
	match
	rule int
	end  End
}

// What the API of each kind calls the writes.
const (
	creates       = "create"
	updates       = "update"
	deletes       = "delete"
	replaces      = "delete, create"
	binds         = "bind"
	bindsWhenBusy = "bind, bind"
	rotates       = "rotate"
	// A busy cluster refuses its delete until the operation is cancelled.
	deletesBusy  = "delete, cancel, delete"
	replacesBusy = "delete, cancel, delete, create"
)

const (
	sayAdopt    = "adopt_uid"
	sayToken    = "create_token"
	sayFailed   = "failed"
	sayPlatform = "owned by the platform"
	sayNewVPC   = "has a new uid"
	sayTook     = "Took the object under this ID"
)

var (
	// proven is what lets a create take the object it finds.
	proven = []Proof{TokenProof, DerivedProof, UIDProof, UIDLostToken}
	// strange is an object that somebody else's token names.
	strange = []Proof{OtherToken, DerivedOtherToken, UIDOtherToken}
	// retokened is a configuration whose token isn't the object's.
	retokened = []Proof{OtherToken, LostToken, UIDOtherToken, UIDLostToken}
	unfailed  = []Row{ReadyRow, UnfinishedRow}
	destroys  = []Command{Destroy, AdoptOnlyDestroy}
	silent    = []Command{Destroy, AdoptOnlyDestroy, Refresh}
	keeping   = []Command{KeepFailed}
	binding   = named(VPCSecurityGroups)
	cluster   = named(Cluster)
	webhook   = named(Webhook)
	group     = named(SecurityGroup)
)

// endings decide where a cell ends. The first that matches holds.
var endings = []ending{
	// v0.1.0 lost the UID of such a row. The provider compares the object with
	// everything the row recorded, and takes it for the row's if all of it fits.
	{match{rows: []Row{UnboundRow}, lives: []Live{Unreadable}}, noRule, End{PlanFails, "", Empty, Untouched, quiet}},
	{match{rows: []Row{UnboundRow}, commands: destroys}, noRule, End{Succeeds, deletes, Dropped, Gone, atPlan(sayTook)}},
	{match{rows: []Row{UnboundRow}}, noRule, End{Succeeds, "", Bound, Untouched, atPlan(sayTook)}},

	// A read the platform refuses is never taken for an absent object.
	{match{rows: unfailed, lives: []Live{Unreadable}}, uidRule, End{PlanFails, "", Bound, Untouched, quiet}},
	{match{rows: []Row{TaintedRow}, lives: []Live{Unreadable}}, uidRule, End{PlanFails, "", BoundTainted, Untouched, quiet}},

	// Without a row a destroy and a refresh have nothing to do, whatever is there.
	{match{rows: []Row{NoRow}, commands: silent}, planRule, End{Succeeds, "", Dropped, Untouched, quiet}},
	{match{rows: []Row{NoRow}, lives: []Live{Unreadable}, commands: []Command{AdoptOnly}}, adoptRule, End{ApplyFails, "", Dropped, Untouched, quiet}},
	{match{rows: []Row{NoRow}, lives: []Live{Unreadable}}, proofRule, End{ApplyFails, "", Dropped, Untouched, quiet}},

	// `adopt_only` records what is ours, or that nothing is.
	{match{rows: []Row{NoRow}, lives: slices.Concat(failures, []Live{Creating, Ready, Deleting}), proofs: proven, commands: []Command{AdoptOnly}}, adoptRule, End{Succeeds, "", Bound, Untouched, quiet}},
	{match{rows: []Row{NoRow}, commands: []Command{AdoptOnly}}, adoptRule, End{Succeeds, "", Empty, Untouched, quiet}},
	{match{rows: held, commands: []Command{AdoptOnly}}, adoptRule, End{Succeeds, "", Bound, Untouched, quiet}},

	// The binding writes a list on a VPC it doesn't own, and asks for no proof.
	// It follows its VPC's name, and says so when that is another VPC now.
	{match{kind: binding, was: []Live{Another}, rows: []Row{NoRow}}, uidRule, End{Succeeds, binds, Bound, Untouched, atPlan(sayNewVPC)}},
	{match{kind: binding, rows: []Row{NoRow}, lives: []Live{Absent, Deleting}}, uidRule, End{ApplyFails, "", Dropped, Untouched, quiet}},
	{match{kind: binding, rows: []Row{NoRow}, lives: []Live{Creating}}, noRule, End{Succeeds, binds, Bound, Untouched, quiet}},
	{match{kind: binding, rows: []Row{NoRow}, lives: failures}, noRule, End{ApplyFails, binds, BoundTainted, Untouched, quiet}},
	{match{kind: binding, rows: []Row{NoRow}}, noRule, End{Succeeds, binds, Bound, Untouched, quiet}},

	// Without a row, a create needs a name, and an object under it needs proof.
	{match{rows: []Row{NoRow}, lives: []Live{Leftover}, proofs: []Proof{Unnamed}}, nameRule, End{ApplyFails, "", Dropped, Untouched, both(sayAdopt)}},
	{match{rows: []Row{NoRow}, proofs: []Proof{Unnamed}}, nameRule, End{ApplyFails, "", Dropped, Untouched, both(sayToken)}},
	{match{rows: []Row{NoRow}, lives: []Live{Leftover}}, nameRule, End{Succeeds, creates, Bound, New, both(sayAdopt)}},
	// A webhook has no name, so a create beside a UID that isn't there could be a second one.
	{match{kind: webhook, rows: []Row{NoRow}, lives: []Live{Absent}, proofs: []Proof{UIDProof, OtherUID}}, proofRule, End{ApplyFails, "", Dropped, Untouched, both(sayAdopt)}},
	{match{rows: []Row{NoRow}, lives: []Live{Absent, Deleting}}, nameRule, End{Succeeds, creates, Bound, New, quiet}},
	{match{rows: []Row{NoRow}, proofs: platforms}, proofRule, End{ApplyFails, "", Dropped, Untouched, both(sayPlatform)}},
	{match{rows: []Row{NoRow}, lives: failures, proofs: proven, commands: keeping}, failedRule, End{Succeeds, "", Bound, Untouched, both(sayFailed)}},
	{match{rows: []Row{NoRow}, lives: failedCreates, proofs: proven}, failedRule, End{ApplyFails, "", BoundTainted, Untouched, both(sayFailed)}},
	{match{rows: []Row{NoRow}, lives: failures, proofs: proven}, failedRule, End{ApplyFails, "", Dropped, Untouched, both(sayFailed)}},
	{match{rows: []Row{NoRow}, proofs: []Proof{UIDLostToken}, kind: Kind.retagged}, takeoverRule, End{Succeeds, updates, Bound, Untouched, quiet}},
	{match{rows: []Row{NoRow}, proofs: proven, kind: webhook}, takeoverRule, End{Succeeds, rotates, Bound, Untouched, quiet}},
	{match{rows: []Row{NoRow}, proofs: proven}, takeoverRule, End{Succeeds, "", Bound, Untouched, quiet}},
	{match{rows: []Row{NoRow}, proofs: strange}, proofRule, End{ApplyFails, "", Dropped, Untouched, both(sayToken)}},
	{match{rows: []Row{NoRow}}, proofRule, End{ApplyFails, "", Dropped, Untouched, both(sayAdopt)}},

	// With a row, the UID is all that counts.
	{match{rows: []Row{TaintedRow}, commands: []Command{Refresh}}, uidRule, End{Succeeds, "", BoundTainted, Untouched, quiet}},
	{match{commands: []Command{Refresh}}, uidRule, End{Succeeds, "", Bound, Untouched, quiet}},
	{match{lives: []Live{Deleting}, commands: destroys}, uidRule, End{Succeeds, "", Dropped, Untouched, quiet}},
	{match{kind: binding, rows: []Row{TaintedRow}, lives: failures}, noRule, End{ApplyFails, binds, BoundTainted, Untouched, quiet}},
	{match{kind: binding, lives: failures, commands: destroys}, noRule, End{ApplyFails, binds, Bound, Untouched, quiet}},
	{match{kind: binding, commands: destroys}, noRule, End{Succeeds, binds, Dropped, Untouched, quiet}},
	{match{kind: cluster, lives: []Live{Creating}, commands: destroys}, uidRule, End{Succeeds, deletesBusy, Dropped, Gone, quiet}},
	{match{commands: destroys}, uidRule, End{Succeeds, deletes, Dropped, Gone, quiet}},

	// Terraform replaces what is tainted.
	{match{rows: []Row{TaintedRow}, proofs: []Proof{Unnamed}}, nameRule, End{ApplyFails, "", BoundTainted, Untouched, both(sayToken)}},
	{match{kind: binding, rows: []Row{TaintedRow}, lives: []Live{Deleting}}, uidRule, End{ApplyFails, "", Dropped, Untouched, quiet}},
	{match{kind: binding, rows: []Row{TaintedRow}}, noRule, End{Succeeds, bindsWhenBusy, Bound, Untouched, quiet}},
	{match{kind: webhook, rows: []Row{TaintedRow}, proofs: []Proof{OtherUID}}, proofRule, End{ApplyFails, "", BoundTainted, Untouched, both(sayAdopt)}},
	{match{rows: []Row{TaintedRow}, lives: []Live{Deleting}}, uidRule, End{Succeeds, creates, Bound, New, quiet}},
	{match{kind: cluster, rows: []Row{TaintedRow}, lives: []Live{Creating}}, uidRule, End{Succeeds, replacesBusy, Bound, New, quiet}},
	{match{rows: []Row{TaintedRow}}, uidRule, End{Succeeds, replaces, Bound, New, quiet}},

	// A plain apply over the object of the row.
	{match{rows: []Row{UnfinishedRow}, lives: []Live{Deleting}}, stoppedRule, End{ApplyFails, "", Bound, Untouched, quiet}},
	{match{kind: Kind.retagged, proofs: retokened, lives: []Live{Deleting}}, uidRule, End{ApplyFails, "", Bound, Untouched, quiet}},

	// Only a create that provably failed is replaced, once its failure is final.
	{match{lives: failures, proofs: retokened, commands: keeping}, failedRule, End{Succeeds, updates, Bound, Untouched, atPlan(sayFailed)}},
	{match{lives: failures, commands: keeping}, failedRule, End{Succeeds, "", Bound, Untouched, atPlan(sayFailed)}},
	{match{lives: []Live{FailedCreate}, proofs: []Proof{Unnamed}}, nameRule, End{ApplyFails, "", Bound, Untouched, both(sayToken)}},
	{match{lives: []Live{FailedCreate, CancelledCreate}}, failedRule, End{Succeeds, replaces, Bound, New, atPlan(sayFailed)}},
	{match{kind: binding, rows: []Row{UnfinishedRow}, lives: failures}, noRule, End{ApplyFails, "", Bound, Untouched, quiet}},
	{match{kind: binding, lives: failures}, noRule, End{ApplyFails, binds, Bound, Untouched, quiet}},
	// A security group is only its rules, so sending them again repairs it.
	{match{kind: group, rows: []Row{ReadyRow}, lives: failures}, noRule, End{Succeeds, updates, Bound, Untouched, quiet}},
	{match{lives: failures}, failedRule, End{ApplyFails, "", Bound, Untouched, both(sayFailed)}},

	{match{kind: Kind.retagged, proofs: retokened}, uidRule, End{Succeeds, updates, Bound, Untouched, quiet}},
	{match{rows: []Row{UnfinishedRow}}, stoppedRule, End{Succeeds, "", Bound, Untouched, quiet}},
	{match{}, uidRule, End{Succeeds, "", Bound, Untouched, quiet}},
}

// refreshed is the cell as the plan sees it. A refresh drops a row whose
// object is gone or replaced, and an empty one, so what is left is a cell
// without a row.
func (c Cell) refreshed() Cell {
	bound := slices.Contains(held, c.Row)
	switch {
	case c.Row == EmptyRow, bound && c.Live == Absent, c.Row == UnboundRow && c.Live == Absent:
		c.Row = NoRow
	case bound && c.Live == Another:
		c.Row, c.Live = NoRow, Ready
	}
	return c
}

// End is where the cell has to end. The number is the rule that decides it,
// or 0 for one that no rule of the design does.
func (c Cell) End() (End, int) {
	e := endings[c.ending()]
	return e.end, e.rule
}

// Settles reports whether the object has to be ready once the cell's command
// is done. An apply that succeeds while it isn't hides unfinished work.
func (c Cell) Settles() bool {
	end, _ := c.End()
	return c.Kind.Settles && c.Command == Apply && end.Exit == Succeeds && c.Live != Deleting
}

// ending is the index of the first ending that holds. The last one holds for
// every cell.
func (c Cell) ending() int {
	seen := c.refreshed()
	return slices.IndexFunc(endings, func(e ending) bool { return oneOf(e.was, c.Live) && e.holds(seen) })
}

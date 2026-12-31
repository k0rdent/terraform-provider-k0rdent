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
	// BoundElsewhere means the row now has a UID that matched neither the original
	// row nor the live object.
	BoundElsewhere RowAfter = "bound to an unknown UID"
	// BoundTainted is Bound, and Terraform replaces the object.
	BoundTainted RowAfter = "bound, tainted"
)

// Object is what the platform has under the name after a command.
type Object string

const (
	// Untouched means the command didn't change the object. A deletion already in
	// progress may still finish.
	Untouched Object = "untouched"
	New       Object = "new"
	Gone      Object = "none"
)

// End is the expected outcome of a decision table cell.
type End struct {
	Exit Exit
	// Sent lists the command's writes in order.
	Sent   string
	Row    RowAfter
	Object Object
	Says   Words
}

// Words lists the text fragments expected in diagnostics. Use "" when no
// specific text is required.
type Words struct {
	// Plan is the text expected in a plan warning.
	Plan string
	// Apply is the text expected in an apply error or warning.
	Apply string
}

var quiet Words

func atPlan(text string) Words { return Words{Plan: text} }

// both specifies the same diagnostic text for a plan warning and an apply
// refusal. An error during planning would also block destroy.
func both(text string) Words { return Words{text, text} }

// These constants identify the rule behind each expected outcome. Entries
// without a numbered rule use noRule.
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

// API operation names for each resource type's writes.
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
	// proven indicates that the create has sufficient evidence to adopt the
	// existing object.
	proven = []Proof{TokenProof, DerivedProof, UIDProof, UIDLostToken}
	// strange identifies an object with another configuration's create token.
	strange = []Proof{OtherToken, DerivedOtherToken, UIDOtherToken}
	// retokened is a configuration whose token isn't the object's.
	retokened = []Proof{OtherToken, LostToken, UIDOtherToken, UIDLostToken}
	unfailed  = []Row{ReadyRow, UnfinishedRow}
	destroys  = []Command{Destroy, AdoptOnlyDestroy}
	silent    = []Command{Destroy, AdoptOnlyDestroy, Refresh}
	keeping   = []Command{KeepFailed}
	binding   = named(VPCSecurityGroups)
	cluster   = named(Cluster)
	fileStore = named(FileStore)
	webhook   = named(Webhook)
	group     = named(SecurityGroup)
)

// endings lists the rules for a cell's expected outcome in priority order. The
// first match determines the result.
var endings = []ending{
	// A v0.1.0 row lost its UID. Recovery compares the live object with the
	// settings retained in state.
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

	// `adopt_only` records the object the configuration can adopt, or an empty row
	// if none qualifies.
	{match{rows: []Row{NoRow}, lives: slices.Concat(failures, []Live{Creating, Ready, Deleting}), proofs: proven, commands: []Command{AdoptOnly}}, adoptRule, End{Succeeds, "", Bound, Untouched, quiet}},
	{match{rows: []Row{NoRow}, commands: []Command{AdoptOnly}}, adoptRule, End{Succeeds, "", Empty, Untouched, quiet}},
	{match{rows: held, commands: []Command{AdoptOnly}}, adoptRule, End{Succeeds, "", Bound, Untouched, quiet}},

	// The binding sets a list on a VPC without requiring proof of VPC ownership. It
	// follows the configured name and reports when that name identifies a different
	// VPC.
	{match{kind: binding, was: []Live{Another}, rows: []Row{NoRow}}, uidRule, End{Succeeds, binds, Bound, Untouched, atPlan(sayNewVPC)}},
	{match{kind: binding, rows: []Row{NoRow}, lives: []Live{Absent, Deleting}}, uidRule, End{ApplyFails, "", Dropped, Untouched, quiet}},
	{match{kind: binding, rows: []Row{NoRow}, lives: []Live{Creating}}, noRule, End{Succeeds, binds, Bound, Untouched, quiet}},
	{match{kind: binding, rows: []Row{NoRow}, lives: failures}, noRule, End{ApplyFails, binds, BoundTainted, Untouched, quiet}},
	{match{kind: binding, rows: []Row{NoRow}}, noRule, End{Succeeds, binds, Bound, Untouched, quiet}},

	// Without a row, an object under the name of a create needs proof. A create
	// without a name makes up a new one, so nothing can be under it.
	{match{rows: []Row{NoRow}, lives: []Live{Leftover}}, nameRule, End{Succeeds, creates, Bound, New, both(sayAdopt)}},
	{match{rows: []Row{NoRow}, proofs: []Proof{Unnamed}}, nameRule, End{Succeeds, creates, Bound, New, quiet}},
	// A webhook has no name to look up. If the recorded UID is missing on the
	// platform, another create could duplicate the subscription.
	{match{kind: webhook, rows: []Row{NoRow}, lives: []Live{Absent}, proofs: []Proof{UIDProof, OtherUID}}, proofRule, End{ApplyFails, "", Dropped, Untouched, both(sayAdopt)}},
	{match{rows: []Row{NoRow}, lives: []Live{Absent, Deleting}}, nameRule, End{Succeeds, creates, Bound, New, quiet}},
	{match{rows: []Row{NoRow}, proofs: platforms}, proofRule, End{ApplyFails, "", Dropped, Untouched, both(sayPlatform)}},
	// The platform allows two subscriptions with one URL and the same events.
	{match{kind: webhook, rows: []Row{NoRow}, lives: []Live{Ready}, proofs: []Proof{NoProof}}, nameRule, End{Succeeds, creates, Bound, New, atPlan(sayAdopt)}},
	{match{rows: []Row{NoRow}, lives: failures, proofs: proven, commands: keeping}, failedRule, End{Succeeds, "", Bound, Untouched, both(sayFailed)}},
	{match{rows: []Row{NoRow}, lives: failedCreates, proofs: proven}, failedRule, End{ApplyFails, "", BoundTainted, Untouched, both(sayFailed)}},
	{match{kind: fileStore, rows: []Row{NoRow}, lives: []Live{FailedLater}, proofs: proven}, takeoverRule, End{Succeeds, updates, Bound, Untouched, quiet}},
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
	{match{lives: []Live{FailedCreate, CancelledCreate}}, failedRule, End{Succeeds, replaces, Bound, New, atPlan(sayFailed)}},
	{match{kind: binding, rows: []Row{UnfinishedRow}, lives: failures}, noRule, End{ApplyFails, "", Bound, Untouched, quiet}},
	{match{kind: binding, lives: failures}, noRule, End{ApplyFails, binds, Bound, Untouched, quiet}},
	// Resending the security group's rules retries the failed rule change.
	{match{kind: group, rows: []Row{ReadyRow}, lives: failures}, noRule, End{Succeeds, updates, Bound, Untouched, quiet}},
	{match{kind: fileStore, rows: unfailed, lives: []Live{FailedLater}}, noRule, End{Succeeds, updates, Bound, Untouched, atPlan("The last change to the file store failed")}},
	{match{lives: failures}, failedRule, End{ApplyFails, "", Bound, Untouched, both(sayFailed)}},

	{match{kind: Kind.retagged, proofs: retokened}, uidRule, End{Succeeds, updates, Bound, Untouched, quiet}},
	{match{rows: []Row{UnfinishedRow}}, stoppedRule, End{Succeeds, "", Bound, Untouched, quiet}},
	{match{}, uidRule, End{Succeeds, "", Bound, Untouched, quiet}},
}

// refreshed returns the cell after refresh. Refresh removes empty rows and rows
// whose objects are missing or have been replaced. The plan then sees no row.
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

// End returns the expected outcome and rule number of the first matching entry.
// The rule number is zero for entries marked noRule.
func (c Cell) End() (End, int) {
	e := endings[c.ending()]
	return e.end, e.rule
}

// Settles reports whether the object must be ready when the command finishes.
// If so, a successful apply with an unfinished operation is a test failure.
func (c Cell) Settles() bool {
	end, _ := c.End()
	return c.Kind.Settles && c.Command == Apply && end.Exit == Succeeds && c.Live != Deleting
}

// ending returns the index of the first matching rule. The last rule matches
// every cell.
func (c Cell) ending() int {
	seen := c.refreshed()
	return slices.IndexFunc(endings, func(e ending) bool { return oneOf(e.was, c.Live) && e.holds(seen) })
}

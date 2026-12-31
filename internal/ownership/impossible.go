package ownership

import "slices"

// match selects cells. An empty list, or a nil kind, selects every value.
type match struct {
	kind func(Kind) bool
	// was is the live state before the refresh. Only an ending asks for it.
	was      []Live
	rows     []Row
	lives    []Live
	proofs   []Proof
	commands []Command
}

func (m match) holds(c Cell) bool {
	return (m.kind == nil || m.kind(c.Kind)) && oneOf(m.rows, c.Row) && oneOf(m.lives, c.Live) &&
		oneOf(m.proofs, c.Proof) && oneOf(m.commands, c.Command)
}

func oneOf[T comparable](allowed []T, got T) bool {
	return len(allowed) == 0 || slices.Contains(allowed, got)
}

func not(kind func(Kind) bool) func(Kind) bool {
	return func(k Kind) bool { return !kind(k) }
}

func named(names ...string) func(Kind) bool {
	return func(k Kind) bool { return slices.Contains(names, k.Name) }
}

func (k Kind) hasTag() bool             { return k.Tagged }
func (k Kind) hasOptionalID() bool      { return k.Named }
func (k Kind) derivesTaggedID() bool    { return k.Tagged && k.Named }
func (k Kind) retagged() bool           { return k.Retagged }
func (k Kind) creates() bool            { return k.Creates }
func (k Kind) adoptsOnly() bool         { return k.AdoptsOnly }
func (k Kind) platformOwned() bool      { return k.PlatformOwned }
func (k Kind) provesFailedCreate() bool { return k.FailedCreate != "" }
func (k Kind) rowProvesIt() bool        { return k.RowProvesIt }

type impossible struct {
	match
	why string
}

var (
	// failedCreates lists states with evidence that creation failed. otherFailures
	// lists failures without that evidence.
	failedCreates = []Live{FailedCreate, CancelledCreate, FailingCreate}
	otherFailures = []Live{FailedLater, FailedUnknown}
	failures      = slices.Concat(failedCreates, otherFailures)
	rowless       = []Row{NoRow, EmptyRow}
	held          = []Row{ReadyRow, UnfinishedRow, TaintedRow}
	// readable are the proofs that only a readable object shows.
	readable = []Proof{
		OtherToken, LostToken, DerivedLostToken, DerivedOtherToken, UIDOtherToken, UIDLostToken, OtherUID, OwnedByPlatform, UIDOwnedByPlatform,
	}
	platforms = []Proof{OwnedByPlatform, UIDOwnedByPlatform}
)

// impossibles are the cells that can't happen, each with its reason.
var impossibles = []impossible{
	{match{kind: not(Kind.adoptsOnly), commands: []Command{AdoptOnly, AdoptOnlyDestroy}}, "only a cluster has `adopt_only`"},
	{match{kind: not(Kind.adoptsOnly), rows: []Row{EmptyRow}}, "only `adopt_only` saves an empty row"},
	{match{kind: not(named(Cluster)), commands: []Command{KeepFailed}}, "only a cluster has `on_failed`"},
	{match{lives: []Live{Absent, Creating, Ready, Deleting, Another, Leftover, Unreadable}, commands: []Command{KeepFailed}}, "`on_failed` is about a failed cluster"},

	{match{kind: named(Project), rows: []Row{UnfinishedRow}, lives: Lives()}, "its create answers with a finished object"},
	{match{kind: named(Project), lives: slices.Concat(failures, []Live{Creating})}, "its create answers with a finished object"},
	{match{kind: named(Webhook), lives: failures}, "it has no lifecycle that could fail"},
	{match{kind: named(Webhook), lives: []Live{Deleting}}, "its delete is done when the platform answers"},
	{match{kind: named(Webhook), rows: []Row{NoRow}, lives: []Live{Creating}}, "nothing shows a subscription that isn't listed yet"},

	{match{kind: named(VPCSecurityGroups), lives: slices.Concat(failedCreates, []Live{FailedUnknown})}, "its VPC was ready before its groups could fail"},
	{match{kind: not(Kind.provesFailedCreate), lives: failedCreates}, "nothing proves that its create is what failed"},
	{match{kind: Kind.rowProvesIt, rows: rowless, lives: slices.Concat(failedCreates, []Live{FailedLater})}, "without a row nothing recorded the execution of its create"},
	{match{kind: Kind.rowProvesIt, rows: []Row{UnfinishedRow, TaintedRow}, lives: []Live{FailedUnknown}}, "its row recorded the execution of its create"},
	{match{kind: not(named(Cluster)), lives: []Live{CancelledCreate}}, "only a cluster's create can be cancelled"},
	{match{kind: not(named(Cluster)), lives: []Live{FailingCreate}}, "its failure is final"},
	{match{kind: named(FileStore), lives: []Live{FailedUnknown}}, "a failed change leaves the store `active`"},
	{match{kind: named(Subnet), lives: []Live{FailedUnknown}}, "its CIDR shows whether it was ready"},
	{match{kind: named(Network, SecurityGroup, VPCPeering), rows: []Row{NoRow, UnfinishedRow, TaintedRow}, lives: []Live{FailedLater}}, "only a ready row shows that it was ready"},
	{match{rows: []Row{ReadyRow}, lives: slices.Concat(failedCreates, []Live{FailedUnknown})}, "the row shows that it was ready"},

	{match{kind: not(Kind.hasTag), proofs: []Proof{TokenProof, OtherToken, UIDOtherToken}}, "its objects carry no token"},
	{match{kind: not(Kind.derivesTaggedID), proofs: []Proof{DerivedLostToken, DerivedOtherToken}}, "it has no token beside a derived ID"},
	{match{kind: not(Kind.hasOptionalID), proofs: []Proof{DerivedProof, Unnamed}}, "its name is always in the configuration"},
	{match{kind: not(Kind.hasOptionalID), lives: []Live{Leftover}}, "v0.1.0 made no random names for it"},
	{match{kind: not(Kind.TakesToken), proofs: []Proof{LostToken, UIDLostToken}}, "it has no `create_token`"},
	{match{kind: not(Kind.creates), proofs: []Proof{UIDProof, UIDLostToken, OtherUID}}, "it takes no object over"},
	{match{kind: not(Kind.platformOwned), proofs: platforms}, "the platform makes none of them for a cluster"},
	{match{rows: []Row{ReadyRow, UnfinishedRow, TaintedRow, EmptyRow, UnboundRow}, proofs: platforms}, "no create binds an object of the platform"},

	{match{rows: []Row{NoRow, EmptyRow, UnboundRow}, lives: []Live{Another}}, "the row holds no UID that could differ"},
	{match{rows: []Row{ReadyRow}, lives: []Live{Creating}}, "a finished create doesn't go back to creating"},

	{match{kind: named(VPCSecurityGroups, Webhook), rows: []Row{UnboundRow}}, "v0.1.0 kept its identity in the ID"},
	{match{rows: []Row{UnboundRow}, lives: slices.Concat(failures, []Live{Creating, Deleting})}, "v0.1.0 lost the UID during a change of a finished object"},
	{match{rows: []Row{UnboundRow}, proofs: slices.DeleteFunc(Proofs(), func(p Proof) bool { return p == NoProof })}, "a v0.1.0 configuration has an `id` and nothing else"},

	{match{rows: []Row{ReadyRow, UnfinishedRow, TaintedRow, EmptyRow, UnboundRow}, lives: []Live{Leftover}}, "a leftover is an object no row holds"},
	{match{lives: []Live{Leftover}, proofs: slices.Concat(readable, []Proof{UIDProof})}, "the name is free, so nothing under it can prove anything"},
	{match{lives: []Live{Absent}, proofs: readable}, "nothing is there to carry a token or a UID"},
	{match{lives: []Live{Unreadable}, proofs: readable}, "the read shows no token and no UID"},
	{match{rows: rowless, lives: slices.Concat(failures, []Live{Creating, Ready, Deleting, Unreadable}), proofs: []Proof{Unnamed}},
		"without a name nothing is looked up, so the object is a leftover"},
}

// Impossible says why the cell can't happen, or returns "".
func (c Cell) Impossible() string {
	for _, i := range impossibles {
		if i.holds(c) {
			return i.why
		}
	}
	return ""
}

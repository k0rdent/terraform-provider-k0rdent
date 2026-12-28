// Package ownership defines the expected result of each command in a decision
// table. Each case specifies the resource type, the state row, the live object
// under the configured name, and the evidence linking the object to the
// configuration.
//
// TestOwnershipTable runs every possible cell against the fake API and compares
// the observed result with the table's expected outcome.
package ownership

import "fmt"

// Kind is a managed resource and what its API offers for ownership.
type Kind struct {
	Name string
	// Tagged kinds carry the create token in a tag the platform returns.
	Tagged bool
	// Named kinds take an optional `id`. Without one, the ID is derived from
	// the create token.
	Named bool
	// Retagged kinds write a changed create token to an object they hold.
	Retagged bool
	// Settles is false for a kind whose create answers with a finished object.
	Settles bool
	// Creates is false for the binding, which sets a list on a VPC the
	// platform owns.
	Creates bool
	// AdoptsOnly kinds have `adopt_only`.
	AdoptsOnly bool
	// FailedCreate identifies the evidence that creation failed. It's "" for
	// resource types that can't establish this. The provider doesn't automatically
	// replace failed objects of those types.
	FailedCreate string
	// RowProvesIt is set where that proof needs what the row recorded.
	RowProvesIt bool
	// PlatformOwned kinds have objects that the platform makes for a cluster.
	PlatformOwned bool
}

// TakesToken reports whether the kind has `create_token`.
func (k Kind) TakesToken() bool { return k.Tagged || k.Named }

const (
	Cluster           = "cluster"
	InstanceGroup     = "instance group"
	FileStore         = "file store"
	Network           = "network"
	Subnet            = "subnet"
	SecurityGroup     = "security group"
	VPCPeering        = "VPC peering"
	VPCSecurityGroups = "VPC security groups"
	Webhook           = "webhook subscription"
	Project           = "project"
)

// Kinds are the ten managed resources.
func Kinds() []Kind {
	return []Kind{
		{
			Name: Cluster, Tagged: true, Retagged: true, Settles: true, Creates: true, AdoptsOnly: true,
			FailedCreate: "the stages of a create in its last operation, or the execution the row recorded",
		},
		{
			Name: InstanceGroup, Settles: true, Creates: true,
			FailedCreate: "the execution of its create, which the create's answer names", RowProvesIt: true,
		},
		{
			Name: FileStore, Named: true, Settles: true, Creates: true,
			FailedCreate: "the state, which a failed resize or delete doesn't leave",
		},
		{Name: Network, Tagged: true, Named: true, Settles: true, Creates: true, PlatformOwned: true},
		{
			Name: Subnet, Tagged: true, Named: true, Settles: true, Creates: true, PlatformOwned: true,
			FailedCreate: "no CIDR, which only a finished create sets",
		},
		{Name: SecurityGroup, Tagged: true, Named: true, Settles: true, Creates: true, PlatformOwned: true},
		{Name: VPCPeering, Tagged: true, Named: true, Settles: true, Creates: true},
		{Name: VPCSecurityGroups, Settles: true},
		{Name: Webhook, Creates: true},
		{Name: Project, Named: true, Creates: true},
	}
}

// Row is what state holds for the object.
type Row string

const (
	// NoRow is an empty state, such as after a lost runner.
	NoRow Row = "no row"
	// ReadyRow is bound to a UID and its create finished.
	ReadyRow Row = "ready row"
	// UnfinishedRow is bound to a UID, untainted, and its create was stopped.
	UnfinishedRow Row = "unfinished row"
	// TaintedRow is bound to a UID, and Terraform replaces its object.
	TaintedRow Row = "tainted row"
	// EmptyRow is the row `adopt_only` saves when no object qualifies for adoption.
	EmptyRow Row = "empty row"
	// UnboundRow is a v0.1.0 row that lost its UID and has an `id` the user chose.
	UnboundRow Row = "row without a UID"
)

// Rows are all row states.
func Rows() []Row {
	return []Row{NoRow, ReadyRow, UnfinishedRow, TaintedRow, EmptyRow, UnboundRow}
}

// Live is what the platform has under the name.
type Live string

const (
	Absent   Live = "absent"
	Creating Live = "creating"
	Ready    Live = "ready"
	Deleting Live = "deleting"
	// FailedCreate means the provider can trace the failure to the create
	// operation.
	FailedCreate Live = "create failed"
	// CancelledCreate is FailedCreate after somebody cancelled the create.
	CancelledCreate Live = "create cancelled"
	// FailingCreate is FailedCreate while the platform may still bring the
	// object back.
	FailingCreate Live = "create failing"
	// FailedLater means the object was ready before a change or delete failed.
	FailedLater Live = "change failed"
	// FailedUnknown means the evidence doesn't distinguish a failed create from a
	// later failure.
	FailedUnknown Live = "failed"
	// Another is a ready object with a UID the row doesn't hold.
	Another Live = "another"
	// Leftover means the configured name is free, but an object created by v0.1.0
	// still exists under a randomly generated name.
	Leftover Live = "leftover"
	// Unreadable is a read the platform refuses.
	Unreadable Live = "unreadable"
)

// Lives are all live states.
func Lives() []Live {
	return []Live{
		Absent, Creating, Ready, Deleting, FailedCreate, CancelledCreate, FailingCreate, FailedLater, FailedUnknown,
		Another, Leftover, Unreadable,
	}
}

// Proof is what ties the live object to the configuration.
type Proof string

const (
	// TokenProof is an object that carries the configured create token.
	TokenProof Proof = "token"
	// DerivedProof is an object at the ID the create token derives.
	DerivedProof Proof = "derived ID"
	// DerivedLostToken means the object has the derived ID but lacks the token its
	// resource type normally carries.
	DerivedLostToken Proof = DerivedProof + ", " + LostToken
	// DerivedOtherToken is an object at that ID with another token.
	DerivedOtherToken Proof = DerivedProof + ", " + OtherToken
	// OtherToken is an object that carries another create token.
	OtherToken Proof = "other token"
	// LostToken means the configuration specifies a create token but the object
	// lacks one.
	LostToken Proof = "no token on the object"
	// NoProof is a configuration with an `id` and nothing else.
	NoProof Proof = "none"
	// UIDProof is a configuration whose `adopt_uid` names the object.
	UIDProof Proof = "adopt_uid"
	// UIDOtherToken is UIDProof with a live create token that differs from the
	// configured token.
	UIDOtherToken Proof = UIDProof + ", " + OtherToken
	// UIDLostToken is UIDProof with a configured token that's missing from the
	// object.
	UIDLostToken Proof = UIDProof + ", " + LostToken
	// OtherUID is a configuration whose `adopt_uid` names another object.
	OtherUID Proof = "wrong adopt_uid"
	// OwnedByPlatform is an object that the platform made for a cluster.
	OwnedByPlatform Proof = "owned by the platform"
	// UIDOwnedByPlatform is OwnedByPlatform whose UID is in `adopt_uid`.
	UIDOwnedByPlatform Proof = "adopt_uid, owned by the platform"
	// Unnamed is a configuration with neither `id` nor `create_token`.
	Unnamed Proof = "no name"
)

// Proofs are all proofs.
func Proofs() []Proof {
	return []Proof{
		TokenProof, DerivedProof, DerivedLostToken, DerivedOtherToken, OtherToken, LostToken, NoProof,
		UIDProof, UIDOtherToken, UIDLostToken, OtherUID, OwnedByPlatform, UIDOwnedByPlatform, Unnamed,
	}
}

// Command is what the user runs: a plan and the apply of that saved plan.
type Command string

const (
	Apply Command = "apply"
	// KeepFailed is an apply with `on_failed = "keep"`.
	KeepFailed Command = "on_failed keep apply"
	AdoptOnly  Command = "adopt_only apply"
	Destroy    Command = "destroy"
	// AdoptOnlyDestroy is a destroy whose configuration still has `adopt_only`.
	AdoptOnlyDestroy Command = "adopt_only destroy"
	Refresh          Command = "refresh-only apply"
)

// Commands are all commands.
func Commands() []Command {
	return []Command{Apply, KeepFailed, AdoptOnly, Destroy, AdoptOnlyDestroy, Refresh}
}

// Cell is one case.
type Cell struct {
	Kind    Kind
	Row     Row
	Live    Live
	Proof   Proof
	Command Command
}

// Name names the cell in a test.
func (c Cell) Name() string {
	return fmt.Sprintf("%s/%s/%s/%s/%s", c.Kind.Name, c.Row, c.Live, c.Proof, c.Command)
}

// Cells includes every combination, even those that can't occur.
func Cells() []Cell {
	var out []Cell
	for _, kind := range Kinds() {
		for _, row := range Rows() {
			for _, live := range Lives() {
				for _, proof := range Proofs() {
					for _, command := range Commands() {
						out = append(out, Cell{kind, row, live, proof, command})
					}
				}
			}
		}
	}
	return out
}

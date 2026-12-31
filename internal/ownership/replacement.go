package ownership

import (
	"fmt"
	"slices"
)

// Order is which half of a replacement Terraform applies first.
type Order string

const (
	DeleteFirst Order = "delete first"
	// CreateFirst is `create_before_destroy`.
	CreateFirst Order = "create first"
)

// Replacement models a ready object under the name in state and a configuration
// requesting a different name. The object at the new name determines whether
// apply may delete the original. Bindings and webhooks lack names that another
// object can occupy.
type Replacement struct {
	Kind  Kind
	Row   Row
	Order Order
	// There is what the platform has under the new name.
	There Live
	// Late is set if the object appeared under the new name after planning.
	Late bool
	// Proof is what ties it to the configuration.
	Proof Proof
	// Differs is set if it has another value for a setting that the API can't
	// change. A security group has no such setting.
	Differs bool
	Command Command
	// NoRefresh is `-refresh=false`.
	NoRefresh bool
}

// Name names the case in a test.
func (r Replacement) Name() string {
	there := string(r.There)
	if r.Late {
		there += " since the plan"
	}
	if r.Differs {
		there += " with another setting"
	}
	command := string(r.Command)
	if r.NoRefresh {
		command += " without a refresh"
	}
	return fmt.Sprintf("%s/%s/%s/%s/%s/%s", r.Kind.Name, r.Row, r.Order, there, r.Proof, command)
}

// ReplacementEnd is where a replacement has to end.
type ReplacementEnd struct {
	Exit Exit
	Sent string
	// Row is Kept if it still refers to the original object and Bound if it refers
	// to the object under the new name.
	Row RowAfter
	// Own is the row's object.
	Own  Object
	Says Words
}

const (
	sayTaken   = "already exists"
	sayPeered  = "already declares"
	sayDiffers = "create-only setting"
)

// Replacements are all cases. Only those that can happen are listed.
func Replacements() []Replacement {
	var out []Replacement
	for _, kind := range Kinds() {
		if !kind.Creates || kind.Name == Webhook {
			continue
		}
		for _, row := range []Row{ReadyRow, TaintedRow} {
			for _, order := range []Order{DeleteFirst, CreateFirst} {
				out = append(out, replacementsOf(Replacement{Kind: kind, Row: row, Order: order})...)
			}
		}
	}
	return out
}

func replacementsOf(r Replacement) []Replacement {
	var out []Replacement
	add := func(there Live, late bool, proof Proof) {
		r.There, r.Late, r.Proof, r.Command, r.NoRefresh = there, late, proof, Apply, false
		out = append(out, r)
	}
	add(Absent, false, NoProof)
	add(Deleting, false, NoProof)
	add(Unreadable, false, NoProof)
	if r.Kind.Settles && r.Order == DeleteFirst {
		add(FailedUnknown, false, UIDProof)
	}
	if r.Kind.AdoptsOnly && r.Order == DeleteFirst {
		add(FailedUnknown, false, UIDProof)
		out[len(out)-1].Command = KeepFailed
	}
	for _, proof := range r.proofs() {
		add(Ready, false, proof)
		if proof == UIDProof && r.Kind.Name != SecurityGroup {
			add(Ready, false, proof)
			out[len(out)-1].Differs = true
		}
		// Nobody can configure the UID of an object that isn't there yet.
		if proof != UIDProof {
			add(Ready, true, proof)
		}
	}
	for _, refresh := range []bool{false, true} {
		destroy := r
		destroy.There, destroy.Late, destroy.Proof, destroy.Command, destroy.NoRefresh = Ready, false, NoProof, Destroy, refresh
		out = append(out, destroy)
	}
	return out
}

// proofs are what can tie an object under the new name to the configuration.
func (r Replacement) proofs() []Proof {
	out := []Proof{NoProof, UIDProof, OtherUID}
	if r.Kind.Tagged {
		out = append(out, TokenProof, OtherToken)
	}
	if r.Kind.PlatformOwned {
		out = append(out, OwnedByPlatform)
	}
	// Terraform retains the ID in state. Only a replacement planned without the
	// prior row's values can derive a different ID.
	if r.Kind.Named && r.Row == TaintedRow {
		out = append(out, DerivedProof)
	}
	return out
}

// End is where the case has to end, and the rule that decides it.
func (r Replacement) End() (ReplacementEnd, int) {
	switch {
	case r.Command == Destroy:
		return ReplacementEnd{Succeeds, deletes, Dropped, Gone, quiet}, planRule
	case r.There == Unreadable:
		return r.refused(quiet), proofRule
	case r.Command == KeepFailed:
		return ReplacementEnd{Succeeds, deletes, Bound, Gone, quiet}, takeoverRule
	case r.There == FailedUnknown:
		return r.refused(both(sayFailed)), failedRule
	case r.Differs:
		return r.refused(both(sayDiffers)), takeoverRule
	case r.There != Ready && r.Order == CreateFirst:
		return ReplacementEnd{Succeeds, "create, delete", Bound, Gone, quiet}, nameRule
	case r.There != Ready:
		return ReplacementEnd{Succeeds, replaces, Bound, Gone, quiet}, nameRule
	}
	return r.endWithReadyDestination()
}

func (r Replacement) endWithReadyDestination() (ReplacementEnd, int) {
	switch {
	case r.Late && r.Order == DeleteFirst:
		// The delete can't compare the settings of an object the plan didn't see.
		return r.refused(both(sayTaken)), proofRule
	case r.Proof == OwnedByPlatform:
		return r.refused(both(sayPlatform)), proofRule
	case slices.Contains(proven, r.Proof):
		return ReplacementEnd{Succeeds, deletes, Bound, Gone, quiet}, takeoverRule
	case r.Proof == OtherToken:
		return r.refused(Words{Plan: sayToken, Apply: sayTaken}), proofRule
	case r.Kind.Name == VPCPeering && r.Row == TaintedRow:
		return r.refused(Words{Plan: sayPeered, Apply: sayTaken}), proofRule
	}
	return r.refused(both(sayTaken)), proofRule
}

func (r Replacement) refused(says Words) ReplacementEnd {
	if r.Late {
		says.Plan = ""
	}
	return ReplacementEnd{ApplyFails, "", Kept, Untouched, says}
}

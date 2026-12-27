package vpc

import (
	"context"
	"iter"
	"maps"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

func checkBindingUID(expected, observed *uuid.UUID, answer behavior.Response, operation string) error {
	if expected == nil || (observed != nil && *observed == *expected) {
		return nil
	}
	if observed == nil {
		return k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, operation, "response did not confirm the VPC's UID")
	}
	return k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, operation, "response reports a different VPC UID")
}

// BindingRequest preserves order and sends an empty array to request the default group.
func BindingRequest(groups []string) k0rdent.VPCSecurityGroupsRequest {
	return k0rdent.VPCSecurityGroupsRequest{SecurityGroups: bindingGroups(groups)}
}

func bindingGroups(groups []string) []string {
	if groups == nil {
		return []string{}
	}
	return groups
}

// BindingObservation is one read of a VPC reduced to what binding logic needs.
// An omitted group list is represented as an empty list.
type BindingObservation struct {
	UID    *uuid.UUID
	Groups []string
	State  *k0rdent.VPCState

	stateMessage *string
}

// ObserveBinding reduces a VPC read to the identity, groups and state that
// binding logic compares.
func ObserveBinding(observed k0rdent.VPC) BindingObservation {
	return BindingObservation{UID: observed.Uid, Groups: bindingGroups(observed.SecurityGroups), State: observed.State, stateMessage: observed.StateMessage}
}

// LifecycleState returns the reported state as a string. It reports false when
// the reply carried no state or an empty one.
func (b BindingObservation) LifecycleState() (string, bool) {
	return bindingLifecycleState(b.State)
}

func bindingLifecycleState(state *k0rdent.VPCState) (string, bool) {
	if state == nil {
		return "", false
	}
	return string(*state), *state != ""
}

// FailureDetail returns the server's state message prefixed with a colon, or
// an empty string when the reply carried no message.
func (b BindingObservation) FailureDetail() string {
	if b.stateMessage == nil || *b.stateMessage == "" {
		return ""
	}
	return ": " + *b.stateMessage
}

// BindingPhase groups the VPC states the binding logic acts on.
type BindingPhase uint8

const (
	// BindingPhaseUnknown is the phase for a state this package does not map.
	BindingPhaseUnknown BindingPhase = iota
	// BindingActive is a VPC whose binding is settled.
	BindingActive
	// BindingRendering is a VPC that is being created or updated.
	BindingRendering
	// BindingDeleting is a VPC that is going away.
	BindingDeleting
	// BindingFailed is a VPC whose last operation failed.
	BindingFailed
)

var bindingPhases = map[string]BindingPhase{
	string(k0rdent.VPCStateActive):   BindingActive,
	string(k0rdent.VPCStateCreating): BindingRendering,
	string(k0rdent.VPCStateUpdating): BindingRendering,
	string(k0rdent.VPCStateDeleting): BindingDeleting,
	string(k0rdent.VPCStateFailed):   BindingFailed,
}

// BindingPhaseOf maps a VPC state string to its phase. An unrecognized or
// empty state gives BindingPhaseUnknown.
func BindingPhaseOf(state string) BindingPhase { return bindingPhases[state] }

// BindingStates returns the VPC state names this package maps to a phase.
func BindingStates() iter.Seq[string] { return maps.Keys(bindingPhases) }

// BindingMode selects how a binding snapshot treats the platform's default
// group.
type BindingMode uint8

const (
	// BindingExplicit reports the groups the VPC carries without a default group lookup.
	BindingExplicit BindingMode = iota
	// BindingDefault resolves the default group and empties the configured groups when it applies.
	BindingDefault
	// BindingInfer skips the lookup when the VPC carries no groups at all.
	BindingInfer
)

// BindingSnapshot is the observed and the configured binding for one VPC. A
// failed default group lookup leaves the observed binding in place and sets
// DefaultLookupError.
type BindingSnapshot struct {
	Attached           []string
	Configured         []string
	UID                *uuid.UUID
	State              *k0rdent.VPCState
	DefaultLookupError error
}

// DescribeBinding resolves the configured groups from a checked observation
// without reading the VPC again.
func (w *BindingWatch) DescribeBinding(ctx context.Context, observed BindingObservation, mode BindingMode) BindingSnapshot {
	binding := BindingSnapshot{
		Attached: observed.Groups, Configured: observed.Groups, UID: observed.UID, State: observed.State,
	}
	if mode == BindingExplicit || (mode == BindingInfer && len(observed.Groups) == 0) {
		return binding
	}
	isDefault, err := w.UsesDefaultBinding(ctx, observed)
	if isDefault {
		binding.Configured = []string{}
	}
	binding.DefaultLookupError = err
	return binding
}

func requireBindingGroups(groups []string, answer behavior.Response, operation string) error {
	if groups == nil {
		return k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, operation, "response is missing required array securityGroups")
	}
	return nil
}

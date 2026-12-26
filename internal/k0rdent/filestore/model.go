// Package filestore contains the shared models for file stores.
package filestore

import (
	"cmp"
	"iter"
	"slices"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/lifecycle"
)

type fileStoreFields k0rdent.FileStore

// FileStore is a file store with the generated wire fields embedded and the
// consumer status converted to this package's types.
type FileStore struct {
	fileStoreFields

	// ConsumerStatus records what the storage backend is enforcing. It can
	// include grants being revoked that are absent from the desired Consumers.
	ConsumerStatus ConsumerStatuses `json:"consumerStatus,omitzero"`

	Operation *lifecycle.Operation `json:"operation,omitempty"`
}

// FromWire copies the wire fields and converts any reported consumer status
// into ConsumerStatuses.
func FromWire(wire k0rdent.FileStore) FileStore {
	store := FileStore{fileStoreFields: fileStoreFields(wire)}
	if wire.ConsumerStatus != nil && *wire.ConsumerStatus != nil {
		store.ConsumerStatus = make(ConsumerStatuses, len(*wire.ConsumerStatus))
		for i, status := range *wire.ConsumerStatus {
			store.ConsumerStatus[i] = ConsumerStatus(status)
		}
	}
	return store
}

// HasConsumerGrants reports whether the desired consumer list is non-empty.
func (f FileStore) HasConsumerGrants() bool {
	return len(valueOr(f.Consumers, nil)) > 0
}

// ConsumersDetached reports whether clearing the grants has settled. A failed
// change can leave Reconciling set after the last grant finishes deleting.
func (f FileStore) ConsumersDetached() bool {
	if f.HasConsumerGrants() {
		return false
	}
	return !valueOr(f.Reconciling, false) ||
		(f.LastChangeFailed() && !f.ConsumerStatus.HasState(k0rdent.FileStoreConsumerStatusStateDeleting))
}

// ConsumerGrant is one consumer of a file store with its type and access level
// filled from the platform defaults.
type ConsumerGrant struct {
	k0rdent.Consumer
	Type        k0rdent.ConsumerType        `json:"type"`
	AccessLevel k0rdent.ConsumerAccessLevel `json:"accessLevel"`
}

// ConsumerRequest describes one consumer to grant. A nil Type or AccessLevel
// leaves that setting out of the request.
type ConsumerRequest struct {
	Ref         string
	Type        *k0rdent.ConsumerType
	AccessLevel *k0rdent.ConsumerAccessLevel
	MountPath   *string
	Network     *ConsumerNetwork
}

// ConsumerNetwork identifies a consumer by its network address when the grant
// is not by reference.
type ConsumerNetwork struct {
	Type       k0rdent.ConsumerNetworkType
	MACAddress *string
	GUID       *string
}

// ConsumerRequests is the set of consumers a caller wants a file store to grant.
type ConsumerRequests []ConsumerRequest

// Optional returns nil for a nil list, so an omitted field stays omitted, and
// otherwise returns the replacement list.
func (requests ConsumerRequests) Optional() *[]k0rdent.Consumer {
	if requests == nil {
		return nil
	}
	return requests.Replacement()
}

// Replacement converts the requests into wire consumers and adds a network
// block only for requests that set one.
func (requests ConsumerRequests) Replacement() *[]k0rdent.Consumer {
	consumers := make([]k0rdent.Consumer, len(requests))
	for i, request := range requests {
		consumer := &consumers[i]
		*consumer = k0rdent.Consumer{
			Ref:         request.Ref,
			Type:        request.Type,
			AccessLevel: request.AccessLevel,
			MountPath:   request.MountPath,
		}
		if network := request.Network; network != nil {
			consumer.Network = k0rdent.Allocate(consumer.Network)
			consumer.Network.Type = network.Type
			consumer.Network.MacAddress = network.MACAddress
			consumer.Network.Guid = network.GUID
		}
	}
	return &consumers
}

// ConsumerGrants fills omitted type and access level with the platform defaults.
func (f FileStore) ConsumerGrants() iter.Seq[ConsumerGrant] {
	return func(yield func(ConsumerGrant) bool) {
		for _, consumer := range valueOr(f.Consumers, nil) {
			if !yield(ConsumerGrant{
				Consumer:    consumer,
				Type:        valueOr(consumer.Type, k0rdent.ConsumerTypeIpAddress),
				AccessLevel: valueOr(consumer.AccessLevel, k0rdent.ConsumerAccessLevelRw),
			}) {
				return
			}
		}
	}
}

// Exports returns a copy of the published locations sorted by server and path,
// plus the preferred tenant location when the API marks one.
func (f FileStore) Exports() (locations []k0rdent.ExportLocation, preferred *k0rdent.ExportLocation) {
	locations = slices.Clone(valueOr(f.ExportLocations, nil))
	slices.SortStableFunc(locations, func(a, b k0rdent.ExportLocation) int {
		return cmp.Or(cmp.Compare(valueOr(a.Server, ""), valueOr(b.Server, "")),
			cmp.Compare(valueOr(a.Path, ""), valueOr(b.Path, "")))
	})
	if i := slices.IndexFunc(locations, func(location k0rdent.ExportLocation) bool {
		return valueOr(location.Preferred, false) && !valueOr(location.AdminOnly, false)
	}); i >= 0 {
		preferred = &locations[i]
	}
	return locations, preferred
}

func valueOr[T any](value *T, fallback T) T {
	if value == nil {
		return fallback
	}
	return *value
}

// LastChangeFailed reports whether the store is in the failed state or carries
// any failure reason or message.
func (f FileStore) LastChangeFailed() bool {
	return (f.State != nil && *f.State == k0rdent.FileStoreStateFailed) ||
		hasText(f.StateReason) || hasText(f.StateMessage) || hasText(f.StatusReason)
}

// ChangeStopped reports whether the platform gave up on a change to an active
// store. Nothing works on the store then, and waiting doesn't help. The next
// accepted update starts the change again. A revocation that fails can leave
// no reason on the store itself, only on its operation and the consumer.
func (f FileStore) ChangeStopped() bool {
	if f.State == nil || *f.State != k0rdent.FileStoreStateActive || f.operationReads(k0rdent.OperationStatusRunning) {
		return false
	}
	return f.operationReads(k0rdent.OperationStatusFailed) || f.LastChangeFailed() || f.ConsumerStatus.revokeFailed()
}

// An operation reads running for as long as the platform works on the store.
func (f FileStore) operationReads(status k0rdent.OperationStatus) bool {
	return f.Operation != nil && f.Operation.Status != nil && *f.Operation.Status == status
}

func (statuses ConsumerStatuses) revokeFailed() bool {
	for _, status := range statuses {
		if status.State != nil && *status.State == k0rdent.FileStoreConsumerStatusStateDeleting &&
			(hasText(status.StateReason) || hasText(status.StatusReason)) {
			return true
		}
	}
	return false
}

// Undelivered reports whether a stopped change left the store short of what
// was asked for, other than by a grant that settled as failed.
func (f FileStore) Undelivered() bool {
	return f.ChangeStopped() && valueOr(f.Reconciling, false) &&
		(f.LastChangeFailed() || !f.ConsumersSettled())
}

func hasText[T ~string](value *T) bool {
	return value != nil && *value != ""
}

// ConsumersSettled reports whether consumer changes have settled. A
// failed grant can keep the reconcile flag set after all grants have settled.
func (f FileStore) ConsumersSettled() bool {
	grantFailed := false
	for _, status := range f.ConsumerStatus {
		if status.State == nil {
			continue
		}
		switch *status.State {
		case k0rdent.FileStoreConsumerStatusStateCreating, k0rdent.FileStoreConsumerStatusStateDeleting:
			return false
		case k0rdent.FileStoreConsumerStatusStateFailed:
			grantFailed = true
		}
	}
	// A change under way can still establish the failed grant.
	grantFailed = grantFailed && !f.operationReads(k0rdent.OperationStatusRunning)
	return grantFailed || f.Reconciling == nil || !*f.Reconciling
}

// ConsumerStatus is the backend's view of one grant, keyed by Ref.
type ConsumerStatus struct {
	// Ref is the IP address or instance group ID of the consumer.
	Ref               *string   `json:"ref,omitempty"`
	ResolvedAddresses *[]string `json:"resolvedAddresses,omitempty"`
	// State says whether the backing store currently enforces the grant.
	State        *k0rdent.FileStoreConsumerStatusState `json:"state,omitempty"`
	StateMessage *string                               `json:"stateMessage,omitempty"`
	StateReason  *k0rdent.FileStoreConsumerStateReason `json:"stateReason,omitempty"`
	StatusReason *string                               `json:"statusReason,omitempty"`
}

// Reason prefers stateReason and recognizes legacy verdict tokens from statusReason.
func (s ConsumerStatus) Reason() *k0rdent.FileStoreConsumerStateReason {
	if s.StateReason != nil {
		return s.StateReason
	}
	switch valueOr(s.StatusReason, "") {
	case "group_no_ready_hosts":
		return new(k0rdent.FileStoreConsumerStateReasonGROUPNOREADYHOSTS)
	case "group_member_set_empty":
		return new(k0rdent.FileStoreConsumerStateReasonGROUPMEMBERSETEMPTY)
	case "network_matched_no_interface":
		return new(k0rdent.FileStoreConsumerStateReasonNETWORKMATCHEDNOINTERFACE)
	case "group_membership_drifted":
		return new(k0rdent.FileStoreConsumerStateReasonGROUPMEMBERSHIPDRIFTED)
	case "group_no_longer_grantable":
		return new(k0rdent.FileStoreConsumerStateReasonGROUPNOLONGERGRANTABLE)
	default:
		return nil
	}
}

// ConsumerStatuses holds the backend's view of every grant on a file store.
type ConsumerStatuses []ConsumerStatus

// ByRef skips missing IDs and keeps the last observed entry per ID.
func (statuses ConsumerStatuses) ByRef() map[string]ConsumerStatus {
	byRef := make(map[string]ConsumerStatus, len(statuses))
	for _, status := range statuses {
		if status.Ref != nil && *status.Ref != "" {
			byRef[*status.Ref] = status
		}
	}
	return byRef
}

// HasState reports whether any grant is in the given state.
func (statuses ConsumerStatuses) HasState(state k0rdent.FileStoreConsumerStatusState) bool {
	for _, status := range statuses {
		if status.State != nil && *status.State == state {
			return true
		}
	}
	return false
}

// GrantFailure classifies why a grant is not enforced. It is the result of
// GrantFailureOf.
type GrantFailure int

const (
	// GrantHasNotFailed means the grant is not in a failed state.
	GrantHasNotFailed GrantFailure = iota
	// GrantFailed means the grant failed for a reason this package does not classify.
	GrantFailed
	// GrantMembershipDrifted means the instance group's members changed after the grant.
	GrantMembershipDrifted
	// GrantNoLongerGrantable means the group can no longer be granted as configured.
	GrantNoLongerGrantable
	grantResolutionFailed
)

// GrantFailureOf classifies a reported state and reason. Only the failed state
// counts as a failure, and an unrecognized reason falls back to GrantFailed.
func GrantFailureOf(state, reason string) GrantFailure {
	if state != string(k0rdent.FileStoreConsumerStatusStateFailed) {
		return GrantHasNotFailed
	}
	switch k0rdent.FileStoreConsumerStateReason(reason) {
	case k0rdent.FileStoreConsumerStateReasonGROUPMEMBERSHIPDRIFTED:
		return GrantMembershipDrifted
	case k0rdent.FileStoreConsumerStateReasonGROUPNOLONGERGRANTABLE:
		return GrantNoLongerGrantable
	case k0rdent.FileStoreConsumerStateReasonGROUPMEMBERSETEMPTY,
		k0rdent.FileStoreConsumerStateReasonGROUPNOREADYHOSTS,
		k0rdent.FileStoreConsumerStateReasonNETWORKMATCHEDNOINTERFACE:
		return grantResolutionFailed
	default:
		return GrantFailed
	}
}

// GrantEnforcement says whether the backend is still enforcing a grant.
type GrantEnforcement int

const (
	// GrantNotEnforced means no grant is in force.
	GrantNotEnforced GrantEnforcement = iota
	// GrantEnforced means the backend is enforcing the grant.
	GrantEnforced
	// GrantMayBeEnforced means the backend is still creating the grant and may already enforce it.
	GrantMayBeEnforced
)

// GrantEnforcementOf decides whether the reported state leaves the grant in
// force. An active grant is enforced and a grant without addresses is not, while
// a creating grant may be and a failed grant that still reports addresses keeps
// the previous grant in place.
func GrantEnforcementOf(state, reason string, hasAddresses bool) GrantEnforcement {
	if state == string(k0rdent.FileStoreConsumerStatusStateActive) {
		return GrantEnforced
	}
	if !hasAddresses {
		return GrantNotEnforced
	}
	if state == string(k0rdent.FileStoreConsumerStatusStateCreating) {
		return GrantMayBeEnforced
	}
	// A failed resolution leaves the previous grant in place.
	switch GrantFailureOf(state, reason) {
	case GrantMembershipDrifted, GrantNoLongerGrantable, grantResolutionFailed:
		return GrantEnforced
	default:
		return GrantNotEnforced
	}
}

// UngrantableGroups returns the configured group refs whose status says they
// can no longer be granted, sorted and without duplicates.
func (statuses ConsumerStatuses) UngrantableGroups(configured []string) []string {
	byRef := statuses.ByRef()
	var groups []string
	for _, ref := range configured {
		status := byRef[ref]
		if GrantFailureOf(string(valueOr(status.State, "")), string(valueOr(status.Reason(), ""))) == GrantNoLongerGrantable {
			groups = append(groups, ref)
		}
	}
	slices.Sort(groups)
	return slices.Compact(groups)
}

type fileStorePageFields k0rdent.FileStorePage

// Page is one page of file stores.
type Page struct {
	fileStorePageFields

	FileStores *[]FileStore `json:"fileStores,omitempty"`
}

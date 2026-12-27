// Package recovery derives durable IDs and verifies ownership when recovering creates.
package recovery

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
)

// CreateTokenTag is the platform tag key for a durable create token.
const CreateTokenTag = "terraform-provider-k0rdent/create-token" // #nosec G101 -- This value is the fixed platform tag key used for create recovery.

// These kinds are the resource type inputs to DeriveCreateID.
const (
	KindNetwork       = "network"
	KindSubnet        = "subnet"
	KindSecurityGroup = "security_group"
	KindFileStore     = "file_store"
	KindVPCPeering    = "vpc_peering"
	KindProject       = "project"
)

// DeriveCreateID returns the same platform ID for the same scope, region,
// resource type, and durable token. Scope is the project ID for a scoped
// resource or the organization ID for a project. Each input is prefixed with
// its byte length as an unsigned varint before hashing. The ID is "tf-"
// followed by the first eight bytes of the SHA-256 digest in lowercase hex.
func DeriveCreateID(scope, region, resourceType, token string) string {
	var frame []byte
	for _, part := range []string{scope, region, resourceType, token} {
		frame = binary.AppendUvarint(frame, uint64(len(part)))
		frame = append(frame, part...)
	}
	digest := sha256.Sum256(frame)
	return "tf-" + hex.EncodeToString(digest[:8])
}

// CreateKey identifies a create across runs by its ID and the token sent in
// the platform tag. An ID alone, derived or not, proves nothing: anyone who
// can create in the scope can create an object under it. A key with no Token
// owns nothing, so an untagged object has to be imported instead.
type CreateKey struct {
	ID, Token string
}

// CreateIdentity is the observed identity of a platform object. Token is the
// value of its create-token tag, or an empty string for an untagged object.
type CreateIdentity struct {
	ID, UID, Token string
}

// Owns reports whether an observed object matches the create proof. An ID and
// a platform UID must be present even when the token matches.
func (k CreateKey) Owns(identity CreateIdentity) bool {
	return identity.UID != "" && k.MatchesProof(identity)
}

// MatchesProof compares the lookup ID and create token without checking the
// UID. Use Owns before adopting. MatchesProof can distinguish a matched proof
// with a missing UID from an ownership mismatch.
func (k CreateKey) MatchesProof(identity CreateIdentity) bool {
	return k.ID != "" && identity.ID == k.ID && k.Token != "" && identity.Token == k.Token
}

// CreateLookup is the result of a read by ID in the create's scope. A lookup
// should set Found only when the platform reports an object.
type CreateLookup[T any] struct {
	Object   T
	Identity CreateIdentity
	Found    bool
}

// CreateReceipt contains a successfully created or recovered object, its
// identity, and whether it was recovered by reading it back.
type CreateReceipt[T any] struct {
	Object   T
	Identity CreateIdentity
	Adopted  bool
}

// OwnershipError means a lookup found an object without sufficient proof that
// this create owns it. Its fields omit both the configured and observed token.
type OwnershipError struct {
	ID     string
	Reason string
}

// Error identifies the object and the missing ownership proof.
func (e *OwnershipError) Error() string {
	return fmt.Sprintf("cannot adopt %q: %s", e.ID, e.Reason)
}

// CreateStatusError reports an unsuccessful create response when the create
// callback supplied an HTTP status without an error.
type CreateStatusError struct {
	ID     string
	Status int
}

// Error identifies the object and the unsuccessful HTTP status.
func (e *CreateStatusError) Error() string {
	return fmt.Sprintf("create %q returned HTTP status %d", e.ID, e.Status)
}

// CreateOrAdopt sends a create and uses a read by ID to resolve a 409 Conflict.
// If lookupFirst is true, it also checks for an existing object before sending
// the create. Both callbacks must use the same platform scope and the create
// callback must send key.ID. A matching read returns the object with Adopted
// set. A mismatched read returns an [OwnershipError] and leaves the existing
// object alone. Callers can use errors.As to inspect either an ownership error
// or an API error supplied by a callback. Other errors, including ambiguous
// transport failures, are returned to the caller without a resend.
func CreateOrAdopt[T any](ctx context.Context, key CreateKey, lookupFirst bool,
	create func(context.Context) (T, CreateIdentity, int, error),
	lookup func(context.Context, string) (CreateLookup[T], error)) (CreateReceipt[T], error) {
	if lookupFirst {
		if receipt, found, err := findCreateOwner(ctx, key, lookup); found || err != nil {
			return receipt, err
		}
	}
	object, identity, status, createErr := create(ctx)
	if createErr == nil && status >= http.StatusOK && status < http.StatusMultipleChoices {
		return CreateReceipt[T]{Object: object, Identity: identity}, nil
	}
	if status == http.StatusConflict {
		if receipt, found, err := findCreateOwner(ctx, key, lookup); found || err != nil {
			return receipt, err
		}
	}
	if createErr == nil {
		return CreateReceipt[T]{}, &CreateStatusError{ID: key.ID, Status: status}
	}
	return CreateReceipt[T]{}, fmt.Errorf("create %q: %w", key.ID, createErr)
}

func findCreateOwner[T any](ctx context.Context, key CreateKey, lookup func(context.Context, string) (CreateLookup[T], error)) (CreateReceipt[T], bool, error) {
	got, err := lookup(ctx, key.ID)
	if err != nil {
		return CreateReceipt[T]{}, false, fmt.Errorf("read %q for create recovery: %w", key.ID, err)
	}
	if !got.Found {
		return CreateReceipt[T]{}, false, nil
	}
	if !key.Owns(got.Identity) {
		return CreateReceipt[T]{}, true, &OwnershipError{ID: key.ID, Reason: key.mismatchReason(got.Identity)}
	}
	return CreateReceipt[T]{Object: got.Object, Identity: got.Identity, Adopted: true}, true, nil
}

func (k CreateKey) mismatchReason(identity CreateIdentity) string {
	switch {
	case k.ID == "" || identity.ID != k.ID:
		return "the platform reported a different ID"
	case identity.UID == "":
		return "the platform reported no UID"
	case k.Token != "":
		return "the create token does not match"
	default:
		return "the object did not provide the required create proof"
	}
}

package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// Writer runs the shared webhook write operations against one wire client. The
// retry policy is applied to every call.
type Writer struct {
	wire   k0rdent.ClientInterface
	policy behavior.RetryPolicy
}

// WritesFromClient builds a Writer that sends through wire and retries
// according to policy.
func WritesFromClient(wire k0rdent.ClientInterface, policy behavior.RetryPolicy) Writer {
	return Writer{wire: wire, policy: policy}
}

// CreateReceipt holds the checked result and the metadata needed after an unreadable reply.
// An accepted reply may supply an ID even if its secret and timestamp cannot be read.
type CreateReceipt struct {
	Value      k0rdent.CreateWebhookSubscriptionResult
	Answer     behavior.Response
	RecoveryID string
}

// CreateWebhookSubscription creates a subscription. The reply body is dropped
// because it holds a signing secret, and RecoveryID carries the ID parsed from
// the raw body when the reply could not be decoded.
func (w Writer) CreateWebhookSubscription(ctx context.Context, body k0rdent.CreateWebhookSubscriptionJSONRequestBody, edits ...k0rdent.RequestEditorFn) (CreateReceipt, error) {
	const operation = "createWebhookSubscription"
	answer, err := behavior.Exchange(ctx, w.policy, http.MethodPost, operation, func(ctx context.Context) (*http.Response, error) {
		return w.wire.CreateWebhookSubscription(ctx, body, edits...)
	})
	if err != nil {
		return CreateReceipt{Answer: answer}, err
	}
	value, err := behavior.Decode[webhookCreateReply](answer, operation, http.StatusCreated)
	var recoveryID string
	if err != nil {
		raw := responseSubscriptionID(answer.Body)
		if id, parseErr := uuid.Parse(raw); parseErr == nil && id != uuid.Nil && id.String() == raw {
			recoveryID = raw
		}
	}
	answer.Body = nil // A successful reply can contain a signing secret.
	return CreateReceipt{Value: k0rdent.CreateWebhookSubscriptionResult(value), Answer: answer, RecoveryID: recoveryID}, err
}

// RotationReceipt carries the rotated secret details with the HTTP answer. An
// identity mismatch returns a receipt with IdentityMismatch set and an error.
type RotationReceipt struct {
	Value            RotateWebhookSubscriptionSecretResult
	Answer           behavior.Response
	IdentityMismatch bool
}

// RotateWebhookSubscriptionSecret checks the receipt belongs to the subscription being rotated.
func (w Writer) RotateWebhookSubscriptionSecret(ctx context.Context, id uuid.UUID, body *k0rdent.RotateWebhookSubscriptionSecretJSONRequestBody, edits ...k0rdent.RequestEditorFn) (RotationReceipt, error) {
	const operation = "rotateWebhookSubscriptionSecret"
	answer, err := behavior.Exchange(ctx, w.policy, http.MethodPost, operation, func(ctx context.Context) (*http.Response, error) {
		if body == nil {
			return w.wire.RotateWebhookSubscriptionSecretWithBody(ctx, id, "application/json", nil, edits...)
		}
		return w.wire.RotateWebhookSubscriptionSecret(ctx, id, *body, edits...)
	})
	if err != nil {
		return RotationReceipt{Answer: answer}, err
	}
	value, err := behavior.Decode[RotateWebhookSubscriptionSecretResult](answer, operation, http.StatusOK)
	reported := value.Id
	if err != nil {
		if idFromBody, parseErr := uuid.Parse(responseSubscriptionID(answer.Body)); parseErr == nil {
			reported = idFromBody
		}
	}
	answer.Body = nil // A successful reply can contain a signing secret.
	if reported != uuid.Nil && reported != id {
		failure := k0rdent.NewAPIError(answer.HTTP, nil)
		failure.Operation = operation
		failure.Message = "response identifies a different webhook subscription"
		return RotationReceipt{Answer: answer, IdentityMismatch: true}, failure
	}
	return RotationReceipt{Value: value, Answer: answer}, err
}

// DeleteWebhookSubscription deletes a subscription and returns the HTTP answer
// so the caller can apply its own absence policy.
func (w Writer) DeleteWebhookSubscription(ctx context.Context, id uuid.UUID, edits ...k0rdent.RequestEditorFn) (behavior.Response, error) {
	return behavior.Exchange(ctx, w.policy, http.MethodDelete, "deleteWebhookSubscription", func(ctx context.Context) (*http.Response, error) {
		return w.wire.DeleteWebhookSubscription(ctx, id, edits...)
	})
}

func responseSubscriptionID(body []byte) string {
	var reply struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(body, &reply) != nil {
		return ""
	}
	return reply.ID
}

type webhookCreateReply k0rdent.CreateWebhookSubscriptionResult

// UnmarshalJSON requires a creation reply that carries an ID, a signing secret
// and a creation time, so a partial reply cannot be mistaken for success.
func (r *webhookCreateReply) UnmarshalJSON(body []byte) error {
	type fields webhookCreateReply
	var value fields
	if err := json.Unmarshal(body, &value); err != nil {
		return err
	}
	if !hasWebhookSecret(value.Id, value.SigningSecret, value.CreatedAt) {
		return errors.New("webhook creation reply requires an ID, signing secret, and creation time")
	}
	*r = webhookCreateReply(value)
	return nil
}

type rotationFields k0rdent.RotateWebhookSubscriptionSecretResult

// RotateWebhookSubscriptionSecretResult is the rotated secret with its version.
// Fields carried over from the wire type hold the ID, signing secret and expiry
// times.
type RotateWebhookSubscriptionSecretResult struct {
	rotationFields

	SecretVersion int64 `json:"secret_version"`
}

// UnmarshalJSON checks the rotation receipt, including the required nullable expiry.
// UnmarshalJSON requires a complete rotation reply: an ID, a signing secret, a
// rotation time, a version of at least 2, and the nullable previous expiry
// field.
func (r *RotateWebhookSubscriptionSecretResult) UnmarshalJSON(body []byte) error {
	type fields RotateWebhookSubscriptionSecretResult
	var wire struct {
		fields
		PreviousExpiry json.RawMessage `json:"previous_secret_expires_at"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		return err
	}
	if !hasWebhookSecret(wire.Id, wire.SigningSecret, wire.RotatedAt) || wire.SecretVersion < 2 || wire.PreviousExpiry == nil {
		return errors.New("webhook rotation reply is incomplete")
	}
	if err := json.Unmarshal(wire.PreviousExpiry, &wire.PreviousSecretExpiresAt); err != nil {
		return err
	}
	*r = RotateWebhookSubscriptionSecretResult(wire.fields)
	return nil
}

func hasWebhookSecret(id uuid.UUID, secret string, issuedAt time.Time) bool {
	return id != uuid.Nil && strings.TrimSpace(secret) != "" && !issuedAt.IsZero()
}

package securitygroup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

const getOperation = "getSecurityGroup"

var groupRoute = k0rdent.Operations[getOperation].Route()

// Client runs the shared security group operations against one wire client.
// The retry policy is applied to every call.
type Client struct {
	wire   k0rdent.ClientInterface
	policy behavior.RetryPolicy
}

// FromClient builds a Client that sends through wire and retries according to
// policy.
func FromClient(wire k0rdent.ClientInterface, policy behavior.RetryPolicy) Client {
	return Client{wire: wire, policy: policy}
}

// Receipt carries the checked group together with the HTTP answer. A scope
// mismatch returns a receipt holding only the answer and an error that
// IsScopeMismatch recognizes.
type Receipt struct {
	Group  Group
	Answer behavior.Response
}

type scopeError struct{ *k0rdent.APIError }

// Unwrap returns the API error so callers can match it with errors.As.
func (e *scopeError) Unwrap() error { return e.APIError }

// IsScopeMismatch reports that a successful reply identified another group.
func IsScopeMismatch(err error) bool {
	var mismatch *scopeError
	return errors.As(err, &mismatch)
}

type groupScope struct{ region, project, id string }

// GetSecurityGroup reads one group and checks its region, project and ID. A
// successful reply for another group returns a scope error.
func (c Client) GetSecurityGroup(ctx context.Context, region, project, id string, edits ...k0rdent.RequestEditorFn) (Receipt, error) {
	scope := groupScope{region: region, project: project, id: id}
	return c.receive(ctx, http.MethodGet, getOperation, http.StatusOK, scope, func(ctx context.Context) (*http.Response, error) {
		return c.wire.GetSecurityGroup(ctx, region, project, id, edits...)
	})
}

// CreateSecurityGroup creates a group in a region and project. When the request
// names an ID, a created group reporting a different ID is a scope error.
func (c Client) CreateSecurityGroup(ctx context.Context, region, project string, body CreateRequest, edits ...k0rdent.RequestEditorFn) (Receipt, error) {
	scope := groupScope{region: region, project: project}
	if body.Id != nil {
		scope.id = *body.Id
	}
	return c.write(ctx, http.MethodPost, "createSecurityGroup", http.StatusCreated, scope, body,
		func(ctx context.Context, payload io.Reader) (*http.Response, error) {
			return c.wire.CreateSecurityGroupWithBody(ctx, region, project, "application/json", payload, edits...)
		})
}

// UpdateSecurityGroup patches a group and returns the updated group. A reply
// naming another group, region or project is a scope error.
func (c Client) UpdateSecurityGroup(ctx context.Context, region, project, id string, body UpdateRequest, edits ...k0rdent.RequestEditorFn) (Receipt, error) {
	scope := groupScope{region: region, project: project, id: id}
	return c.write(ctx, http.MethodPatch, "updateSecurityGroup", http.StatusOK, scope, body,
		func(ctx context.Context, payload io.Reader) (*http.Response, error) {
			return c.wire.UpdateSecurityGroupWithBody(ctx, region, project, id, "application/json", payload, edits...)
		})
}

// DeleteSecurityGroup deletes a group and returns the HTTP answer so the caller
// can apply its own absence policy.
func (c Client) DeleteSecurityGroup(ctx context.Context, region, project, id string, edits ...k0rdent.RequestEditorFn) (behavior.Response, error) {
	return behavior.Exchange(ctx, c.policy, http.MethodDelete, "deleteSecurityGroup", func(ctx context.Context) (*http.Response, error) {
		return c.wire.DeleteSecurityGroup(ctx, region, project, id, edits...)
	})
}

func (c Client) write(ctx context.Context, method, operation string, status int, scope groupScope, input any,
	send func(context.Context, io.Reader) (*http.Response, error)) (Receipt, error) {
	payload, err := json.Marshal(input)
	if err != nil {
		return Receipt{}, k0rdent.NewRequestError(operation, fmt.Errorf("encode request: %w", err))
	}
	return c.receive(ctx, method, operation, status, scope, func(ctx context.Context) (*http.Response, error) {
		return send(ctx, bytes.NewReader(payload))
	})
}

func (c Client) receive(ctx context.Context, method, operation string, status int, scope groupScope,
	send func(context.Context) (*http.Response, error)) (Receipt, error) {
	answer, err := behavior.Exchange(ctx, c.policy, method, operation, send)
	if err != nil {
		return Receipt{Answer: answer}, err
	}
	group, err := behavior.Decode[Group](answer, operation, status)
	if err != nil {
		return Receipt{Answer: answer}, err
	}
	if scope.conflicts(group) {
		failure := k0rdent.NewAPIError(answer.HTTP, answer.Body)
		failure.Operation = operation
		failure.Message = "response identifies a different security group, region, or project"
		return Receipt{Answer: answer}, &scopeError{failure}
	}
	return Receipt{Group: group, Answer: answer}, nil
}

func (s groupScope) conflicts(group Group) bool {
	if s.id != "" && group.Id != "" && s.id != group.Id {
		return true
	}
	if group.SelfLink == nil {
		return false
	}
	path, recognized := groupRoute.Params(*group.SelfLink)
	if !recognized {
		return false
	}
	if s.id == "" {
		s.id = group.Id
	}
	return path["region"] != s.region || path["project"] != s.project || (s.id != "" && path["id"] != s.id)
}

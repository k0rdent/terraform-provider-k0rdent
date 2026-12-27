package subnet

import (
	"context"
	"errors"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/addresspool"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

const getOperation = "getSubnet"

var (
	subnetRoute  = k0rdent.Operations[getOperation].Route()
	networkRoute = k0rdent.Operations["getNetwork"].Route()
)

// Client runs the shared subnet operations against one wire client. The retry
// policy is applied to every call.
type Client struct {
	wire   k0rdent.ClientInterface
	policy behavior.RetryPolicy
}

// FromClient builds a Client that sends through wire and retries according to
// policy.
func FromClient(wire k0rdent.ClientInterface, policy behavior.RetryPolicy) Client {
	return Client{wire: wire, policy: policy}
}

// Receipt carries a decoded value with the HTTP answer it came from. On a
// transport, decode or scope failure the value is the zero value and the answer
// is still set where one exists.
type Receipt[T any] struct {
	Value  T
	Answer behavior.Response
}

type scopeError struct{ *k0rdent.APIError }

// Unwrap returns the API error so callers can match it with errors.As.
func (e *scopeError) Unwrap() error { return e.APIError }

// IsScopeMismatch reports a conflicting subnet, network or address pool scope.
func IsScopeMismatch(err error) bool {
	var mismatch *scopeError
	return errors.As(err, &mismatch)
}

type scope struct{ region, project, network, id string }

// CreateSubnet creates a subnet in a network. It rejects an address pool that
// resolves outside the network's region before sending, and rejects a created
// subnet that names another subnet or parent network.
func (c Client) CreateSubnet(ctx context.Context, region, project, network string, request k0rdent.SubnetCreateRequest, edits ...k0rdent.RequestEditorFn) (Receipt[Subnet], error) {
	const operation = "createSubnet"
	if pool := addresspool.ResolveReference(region, request.AddressPool); pool.Region != region {
		return Receipt[Subnet]{}, &scopeError{&k0rdent.APIError{
			Operation: operation,
			Reason:    "INVALID_ARGUMENT",
			Message:   "address pool must resolve in the network's region",
		}}
	}
	target := scope{region: region, project: project, network: network}
	if request.Id != nil {
		target.id = *request.Id
	}
	receipt, err := receive[Subnet](ctx, c.policy, http.MethodPost, operation, http.StatusCreated, func(ctx context.Context) (*http.Response, error) {
		return c.wire.CreateSubnet(ctx, region, project, network, request, edits...)
	})
	return target.check(receipt, err, operation)
}

// GetSubnet reads one subnet and checks the region, project, network and ID it
// reports. A successful reply for another subnet or parent network is a scope
// error.
func (c Client) GetSubnet(ctx context.Context, region, project, network, id string, edits ...k0rdent.RequestEditorFn) (Receipt[Subnet], error) {
	target := scope{region: region, project: project, network: network, id: id}
	receipt, err := receive[Subnet](ctx, c.policy, http.MethodGet, getOperation, http.StatusOK, func(ctx context.Context) (*http.Response, error) {
		return c.wire.GetSubnet(ctx, region, project, network, id, edits...)
	})
	return target.check(receipt, err, getOperation)
}

// ListSubnets checks the scope of every subnet in one page.
func (c Client) ListSubnets(ctx context.Context, region, project, network string, params *k0rdent.ListSubnetsParams, edits ...k0rdent.RequestEditorFn) (Receipt[Page], error) {
	const operation = "listSubnets"
	target := scope{region: region, project: project, network: network}
	receipt, err := receive[Page](ctx, c.policy, http.MethodGet, operation, http.StatusOK, func(ctx context.Context) (*http.Response, error) {
		return c.wire.ListSubnets(ctx, region, project, network, params, edits...)
	})
	if err != nil {
		return receipt, err
	}
	if receipt.Value.Subnets == nil {
		failure := k0rdent.NewAPIErrorForOperation(receipt.Answer.HTTP, nil, operation)
		failure.Message = "response is missing required array subnets"
		return Receipt[Page]{Answer: receipt.Answer}, failure
	}
	for _, row := range receipt.Value.Subnets {
		if target.conflicts(row) {
			return Receipt[Page]{Answer: receipt.Answer}, mismatchError(receipt.Answer, operation)
		}
	}
	return receipt, nil
}

// DeleteSubnet deletes a subnet and returns the HTTP answer so the caller can
// apply its own absence policy.
func (c Client) DeleteSubnet(ctx context.Context, region, project, network, id string, edits ...k0rdent.RequestEditorFn) (behavior.Response, error) {
	return behavior.Exchange(ctx, c.policy, http.MethodDelete, "deleteSubnet", func(ctx context.Context) (*http.Response, error) {
		return c.wire.DeleteSubnet(ctx, region, project, network, id, edits...)
	})
}

func receive[T any](ctx context.Context, policy behavior.RetryPolicy, method, operation string, status int, send func(context.Context) (*http.Response, error)) (Receipt[T], error) {
	answer, err := behavior.Exchange(ctx, policy, method, operation, send)
	if err != nil {
		return Receipt[T]{Answer: answer}, err
	}
	value, err := behavior.Decode[T](answer, operation, status)
	return Receipt[T]{Value: value, Answer: answer}, err
}

func (s scope) check(receipt Receipt[Subnet], err error, operation string) (Receipt[Subnet], error) {
	if err == nil && s.conflicts(receipt.Value) {
		return Receipt[Subnet]{Answer: receipt.Answer}, mismatchError(receipt.Answer, operation)
	}
	return receipt, err
}

func mismatchError(answer behavior.Response, operation string) error {
	failure := k0rdent.NewAPIError(answer.HTTP, answer.Body)
	failure.Operation = operation
	failure.Message = "response identifies a different subnet or parent network"
	return &scopeError{failure}
}

func (s scope) conflicts(row Subnet) bool {
	if row.Id != nil && *row.Id != "" {
		if s.id != "" && s.id != *row.Id {
			return true
		}
		s.id = *row.Id
	}
	if row.Network != nil {
		if path, known := networkRoute.Params(*row.Network); known &&
			(s.wrongProject(path) || path["id"] != s.network) {
			return true
		}
	}
	if row.SelfLink == nil {
		return false
	}
	path, known := subnetRoute.Params(*row.SelfLink)
	return known && (s.wrongProject(path) || path["networkId"] != s.network || (s.id != "" && path["id"] != s.id))
}

func (s scope) wrongProject(path map[string]string) bool {
	return path["region"] != s.region || path["project"] != s.project
}

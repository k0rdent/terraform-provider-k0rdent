package sdk

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fabric"
)

// CreateNetwork sends one fabric variant and checks that the returned network belongs to the requested project.
func (c *Client) CreateNetwork(ctx context.Context, region, project string, body NetworkCreateRequest, edits ...k0rdent.RequestEditorFn) (Network, error) {
	const operation = "createNetwork"
	payload, err := json.Marshal(body)
	if err != nil {
		return Network{}, k0rdent.NewRequestError(operation, fmt.Errorf("encode request: %w", err))
	}
	scope, err := fabric.ScopeOfNetworkCreate(region, project, payload)
	if err != nil {
		return Network{}, k0rdent.NewRequestError(operation, err)
	}
	return c.receiveNetwork(ctx, scope, http.MethodPost, operation, http.StatusCreated, func(ctx context.Context) (*http.Response, error) {
		return c.wire.CreateNetworkWithBody(ctx, region, project, "application/json", bytes.NewReader(payload), edits...)
	})
}

// GetNetwork reads a network and checks its ID and scope against the request.
func (c *Client) GetNetwork(ctx context.Context, region, project, id string, edits ...k0rdent.RequestEditorFn) (Network, error) {
	scope := fabric.NetworkScope{Region: region, Project: project, ID: id}
	return c.receiveNetwork(ctx, scope, http.MethodGet, "getNetwork", http.StatusOK, func(ctx context.Context) (*http.Response, error) {
		return c.wire.GetNetwork(ctx, region, project, id, edits...)
	})
}

// UpdateNetwork applies metadata changes and checks the returned network.
func (c *Client) UpdateNetwork(ctx context.Context, region, project, id string, body NetworkUpdateRequest, edits ...k0rdent.RequestEditorFn) (Network, error) {
	scope := fabric.NetworkScope{Region: region, Project: project, ID: id}
	return c.receiveNetwork(ctx, scope, http.MethodPatch, "updateNetwork", http.StatusOK, func(ctx context.Context) (*http.Response, error) {
		return c.wire.UpdateNetwork(ctx, region, project, id, body, edits...)
	})
}

// ListNetworks checks each network in a page belongs to the requested project.
func (c *Client) ListNetworks(ctx context.Context, region, project string, params *k0rdent.ListNetworksParams, edits ...k0rdent.RequestEditorFn) (NetworkPage, error) {
	query := fabric.InventoryQuery{Region: region, Project: project, Params: params, RequireComplete: true}
	page, err := fabric.ReadNetworkInventory(ctx, c.policy, query,
		func(row *Network) (string, *string, bool) { return row.ID, row.SelfLink, true },
		func(ctx context.Context) (*http.Response, error) {
			return c.wire.ListNetworks(ctx, region, project, params, edits...)
		})
	return NetworkPage(page), err
}

func (c *Client) receiveNetwork(ctx context.Context, scope fabric.NetworkScope, method, operation string, status int,
	send func(context.Context) (*http.Response, error)) (Network, error) {
	answer, err := behavior.Send(ctx, c.policy, method, operation, send)
	if err != nil {
		return Network{}, err
	}
	network, err := behavior.Decode[Network](answer, operation, status)
	if err != nil {
		return Network{}, err
	}
	if err := scope.Check(network.ID, network.Type, network.SelfLink, answer.HTTP, operation); err != nil {
		return Network{}, err
	}
	return network, nil
}

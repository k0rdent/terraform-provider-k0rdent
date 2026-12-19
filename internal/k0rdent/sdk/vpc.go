package sdk

import (
	"context"
	"fmt"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpc"
)

// WaitForVPCBinding polls until the VPC reports an active binding. It returns the last observed VPC when binding failure, deletion, or the context ends the wait.
func (c *Client) WaitForVPCBinding(ctx context.Context, region, project, id string, interval time.Duration) (k0rdent.VPC, error) {
	client := vpc.BindingClient{Wire: c.wire, Policy: c.policy}
	watch := client.WatchBinding(region, project, id, nil)
	return waitForResource(ctx, id, behavior.WaitOptions{Interval: interval}, string(k0rdent.VPCStateDeleting),
		func(attempt context.Context) (k0rdent.VPC, string, error) {
			observed, _, err := watch.Read(attempt, true)
			if err != nil {
				return k0rdent.VPC{}, "", err
			}
			binding := vpc.ObserveBinding(*observed)
			state, _ := binding.LifecycleState()
			if vpc.BindingPhaseOf(state) == vpc.BindingFailed {
				return *observed, state, fmt.Errorf("the platform reports the VPC as failed%s", binding.FailureDetail())
			}
			return *observed, state, nil
		})
}

// UsesDefaultVPCBinding reports whether the observed VPC has no attached
// groups or holds only its default group. It reads the group for a one-group
// binding so it can check the group's ownership.
func (c *Client) UsesDefaultVPCBinding(ctx context.Context, region, project string, observed k0rdent.VPC) (bool, error) {
	client := vpc.BindingClient{Wire: c.wire, Policy: c.policy}
	return client.UsesDefaultBinding(ctx, region, project, vpc.ObserveBinding(observed))
}

// HasVPCDefaultSecurityGroup checks for the VPC's default group, which can
// exist even when it is absent from the current binding. It stops reading
// security group pages as soon as it confirms ownership.
func (c *Client) HasVPCDefaultSecurityGroup(ctx context.Context, region, project string, observed k0rdent.VPC) (bool, error) {
	reader := vpc.DefaultGroupReader{Wire: c.wire, Policy: c.policy}
	return reader.Find(ctx, region, project, observed.Uid, nil, 0)
}

// GetVPC reads a VPC with its security group binding and checks the returned identity.
func (c *Client) GetVPC(ctx context.Context, region, project, id string, edits ...k0rdent.RequestEditorFn) (k0rdent.VPC, error) {
	client := vpc.BindingClient{Wire: c.wire, Policy: c.policy}
	observed, _, err := client.GetVPC(ctx, region, project, id, vpc.ReadOptions{}, edits...)
	if err != nil {
		return k0rdent.VPC{}, err
	}
	return *observed, nil
}

// ListVPCs reads one page with each VPC's security group binding and checks the catalog's scope.
func (c *Client) ListVPCs(ctx context.Context, region, project string, params *k0rdent.ListVPCsParams, edits ...k0rdent.RequestEditorFn) (k0rdent.VPCPage, error) {
	read := c.vpcCatalog(region, project, edits...)
	return read(ctx, params)
}

func (c *Client) vpcCatalog(region, project string, edits ...k0rdent.RequestEditorFn) vpc.CatalogReader {
	client := vpc.BindingClient{Wire: c.wire, Policy: c.policy}
	return client.Catalog(region, project, true, edits...)
}

// SetVPCSecurityGroups replaces the VPC's binding in the supplied order.
// An empty or nil group slice requests the platform's default group.
// Read the VPC to confirm an accepted binding if its receipt could not be decoded.
func (c *Client) SetVPCSecurityGroups(ctx context.Context, region, project, id string, body k0rdent.VPCSecurityGroupsRequest, edits ...k0rdent.RequestEditorFn) (k0rdent.VPC, error) {
	client := vpc.BindingClient{Wire: c.wire, Policy: c.policy}
	write, _, err := client.SetVPCSecurityGroups(ctx, region, project, id, body.SecurityGroups, nil, edits...)
	return write.Receipt, err
}

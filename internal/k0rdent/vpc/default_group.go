// Package vpc contains shared VPC binding behavior.
package vpc

import (
	"context"
	"errors"
	"iter"
	"net/http"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// GroupOwner is the security group owner the API reports. A group owned by a
// VPC is that VPC's platform default group.
type GroupOwner struct {
	Kind *k0rdent.SecurityGroupOwnerKind `json:"ownerKind,omitempty"`
	ID   *uuid.UUID                      `json:"ownerId,omitempty"`
}

const securityGroupReadOperation = "getSecurityGroup"

var securityGroupRoute = k0rdent.Operations[securityGroupReadOperation].Route()

func (group catalogGroup) identityProblem(region, project, id string) string {
	const wrongGroup = "response identifies a different security group"
	if group.ID != "" && group.ID != id {
		return wrongGroup
	}
	if group.SelfLink == nil {
		return ""
	}
	link, ok := securityGroupRoute.Params(*group.SelfLink)
	if !ok {
		return ""
	}
	if link["region"] != region || link["project"] != project {
		return "response identifies a security group in another region or project"
	}
	if link["id"] != id {
		return wrongGroup
	}
	return ""
}

// OwnsDefaultGroup reports whether the group is the default group of the VPC
// with the given UID. A nil UID or a nil owner ID never matches.
func OwnsDefaultGroup(uid *uuid.UUID, owner GroupOwner) bool {
	return owner.isVPC() && uid != nil && owner.ID != nil && *uid == *owner.ID
}

// HasDefaultGroup checks ownership against a scoped security group listing.
// It stops when it finds the group. An incomplete listing leaves absence unknown.
func HasDefaultGroup[T any](uid *uuid.UUID, groups iter.Seq2[T, error], ownerOf func(T) GroupOwner) (bool, error) {
	if uid == nil {
		return false, k0rdent.NewRequestError(securityGroupCatalogOperation, errors.New("VPC observation is missing its UID"))
	}
	var missingOwnerID bool
	for group, err := range groups {
		if err != nil {
			return false, err
		}
		owner := ownerOf(group)
		if OwnsDefaultGroup(uid, owner) {
			return true, nil
		}
		missingOwnerID = missingOwnerID || (owner.isVPC() && owner.ID == nil)
	}
	if missingOwnerID {
		return false, k0rdent.NewRequestError(securityGroupCatalogOperation, errors.New("security group catalog is missing a VPC owner UID"))
	}
	return false, nil
}

// UsesDefaultBinding reports whether a VPC has an empty binding or holds only
// its own default security group. Older replies may identify the owner by kind
// when either UID is absent.
func (c BindingClient) UsesDefaultBinding(ctx context.Context, region, project string, observed BindingObservation) (bool, error) {
	if err := requireBindingGroups(observed.Groups, behavior.Response{}, "getVPC"); err != nil {
		return false, err
	}
	switch len(observed.Groups) {
	case 0:
		return true, nil
	case 1:
		owner, err := c.readGroupOwner(ctx, region, project, observed.Groups[0])
		if errors.Is(err, k0rdent.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return OwnsDefaultGroup(observed.UID, owner) || ((observed.UID == nil || owner.ID == nil) && owner.isVPC()), nil
	default:
		return false, nil
	}
}

// UsesDefaultBinding reports whether the watched VPC carries no groups or only
// its own default group.
func (w *BindingWatch) UsesDefaultBinding(ctx context.Context, observed BindingObservation) (bool, error) {
	return w.client.UsesDefaultBinding(ctx, w.target.Region, w.target.Project, observed)
}

func (c BindingClient) readGroupOwner(ctx context.Context, region, project, id string) (GroupOwner, error) {
	const operation = securityGroupReadOperation
	answer, err := behavior.Send(ctx, c.Policy, http.MethodGet, operation, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.GetSecurityGroup(ctx, region, project, id)
	})
	if err != nil {
		return GroupOwner{}, err
	}
	group, err := behavior.Decode[catalogGroup](answer, operation, http.StatusOK)
	if err != nil {
		return GroupOwner{}, err
	}
	if problem := group.identityProblem(region, project, id); problem != "" {
		return GroupOwner{}, k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, operation, problem)
	}
	return group.GroupOwner, nil
}

func (o GroupOwner) isVPC() bool {
	return o.Kind != nil && *o.Kind == k0rdent.SecurityGroupOwnerKindVpc
}

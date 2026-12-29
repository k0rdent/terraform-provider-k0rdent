package vpc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

const securityGroupCatalogOperation = "listSecurityGroups"

// DefaultGroupReader searches a region's security group catalog for the group
// a VPC owns. Wire carries the transport and Policy decides which failures are
// retried.
type DefaultGroupReader struct {
	Wire   k0rdent.ClientInterface
	Policy behavior.RetryPolicy
}

type catalogPageFields k0rdent.SecurityGroupPage

type catalogPage struct {
	catalogPageFields
	SecurityGroups []catalogGroup `json:"securityGroups"`
}

type catalogGroup struct {
	ID       string  `json:"id"`
	SelfLink *string `json:"selfLink"`
	GroupOwner
}

// Find stops when a group identifies the VPC as its owner. A nil page size
// uses the API default, and a zero page budget uses the shared default.
func (r DefaultGroupReader) Find(ctx context.Context, region, project string, uid *uuid.UUID, pageSize *int, maxPages int) (bool, error) {
	id, err := r.FindID(ctx, region, project, uid, pageSize, maxPages)
	return id != "", err
}

// FindID reads the same catalog as Find and returns the identified default's ID.
func (r DefaultGroupReader) FindID(ctx context.Context, region, project string, uid *uuid.UUID, pageSize *int, maxPages int) (string, error) {
	if maxPages < 0 {
		return "", k0rdent.NewRequestError(securityGroupCatalogOperation, errors.New("invalid security group catalog page budget"))
	}
	limit, err := catalogPageLimit(pageSize)
	if err != nil {
		return "", err
	}
	type page = behavior.OffsetPage[catalogGroup]
	var pages int
	var rows, total int64
	seen := map[string]bool{}
	sharedBudget := behavior.PageBudgetForLocalLimit(maxPages)
	items := behavior.OffsetItemsWithBudget(ctx, 0, math.MaxInt32, sharedBudget, func(ctx context.Context, offset int64) (page, error) {
		if maxPages > 0 && pages == maxPages {
			return page{}, k0rdent.NewRequestError(securityGroupCatalogOperation, errors.New("security group catalog exceeded the page limit"))
		}
		pages++
		position, err := behavior.OffsetPageNumber(offset)
		if err != nil {
			return page{}, k0rdent.NewRequestError(securityGroupCatalogOperation, err)
		}
		reply, err := r.readPage(ctx, region, project, &k0rdent.ListSecurityGroupsParams{Offset: &position, Limit: limit})
		if err != nil {
			return page{}, err
		}
		if err := checkCatalogDuplicates(reply.Items, seen); err != nil {
			return page{}, err
		}
		rows = offset + int64(len(reply.Items))
		if reply.Total != nil {
			total = *reply.Total
		}
		return reply, nil
	})
	group, found, walkErr := firstDefaultGroup(uid, items, func(group catalogGroup) GroupOwner { return group.GroupOwner })
	// An early end leaves the default group's absence unconfirmed.
	if walkErr == nil && !found && rows < total {
		return "", k0rdent.NewRequestError(securityGroupCatalogOperation, errors.New("empty page before the reported total"))
	}
	if walkErr == nil && found && group.ID == "" {
		return "", k0rdent.NewRequestError(securityGroupCatalogOperation, errors.New("the VPC's default group has no ID"))
	}
	return group.ID, walkErr
}

func catalogPageLimit(pageSize *int) (*int32, error) {
	if pageSize == nil {
		return nil, nil
	}
	size, err := behavior.OffsetPageNumber(int64(*pageSize))
	if err != nil || size == 0 {
		return nil, k0rdent.NewRequestError(securityGroupCatalogOperation, errors.New("invalid security group catalog page size"))
	}
	return &size, nil
}

func checkCatalogDuplicates(groups []catalogGroup, seen map[string]bool) error {
	for _, group := range groups {
		if seen[group.ID] {
			return k0rdent.NewRequestError(securityGroupCatalogOperation, fmt.Errorf("security group catalog repeated group %q", group.ID))
		}
		seen[group.ID] = true
	}
	return nil
}

func (r DefaultGroupReader) readPage(ctx context.Context, region, project string, params *k0rdent.ListSecurityGroupsParams) (behavior.OffsetPage[catalogGroup], error) {
	type page = behavior.OffsetPage[catalogGroup]
	answer, err := behavior.Send(ctx, r.Policy, http.MethodGet, securityGroupCatalogOperation, func(ctx context.Context) (*http.Response, error) {
		return r.Wire.ListSecurityGroups(ctx, region, project, params)
	})
	if err != nil {
		return page{}, err
	}
	value, err := behavior.Decode[catalogPage](answer, securityGroupCatalogOperation, http.StatusOK)
	if err != nil {
		return page{}, err
	}
	if checkErr := value.check(region, project, params.Limit); checkErr != nil {
		return page{}, k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, securityGroupCatalogOperation, checkErr.Error())
	}
	result := page{Items: value.SecurityGroups, Total: value.TotalCount}
	if value.Offset != nil {
		result.Offset = new(int64(*value.Offset))
	}
	if value.Limit != nil {
		result.Limit = int64(*value.Limit)
	} else if params.Limit != nil {
		result.Limit = int64(*params.Limit)
	}
	return result, nil
}

func (p catalogPage) check(region, project string, requestedLimit *int32) error {
	switch {
	case p.SecurityGroups == nil:
		return errors.New("security group catalog is missing its group list")
	case p.NextPageToken != nil && *p.NextPageToken != "":
		return errors.New("security group catalog returned a continuation cursor for an offset request")
	case p.Limit != nil && *p.Limit <= 0:
		return errors.New("security group catalog returned a nonpositive page limit")
	case requestedLimit == nil && p.Offset == nil && p.Limit == nil && p.TotalCount == nil && len(p.SecurityGroups) > 0:
		return errors.New("security group catalog returned no offset paging metadata")
	}
	for _, group := range p.SecurityGroups {
		if group.ID == "" {
			return errors.New("security group catalog returned a group without an ID")
		}
		if problem := group.identityProblem(region, project, group.ID); problem != "" {
			return errors.New(problem)
		}
	}
	return nil
}

// HasDefaultGroup checks the watched VPC's scoped catalog within the caller's page budget.
func (w *BindingWatch) HasDefaultGroup(ctx context.Context, pageSize, maxPages int) (bool, error) {
	return DefaultGroupReader(w.client).Find(ctx, w.target.Region, w.target.Project, w.uid, &pageSize, maxPages)
}

// DefaultGroupID returns the default group of the VPC observed by this watch.
func (w *BindingWatch) DefaultGroupID(ctx context.Context, pageSize, maxPages int) (string, error) {
	return DefaultGroupReader(w.client).FindID(ctx, w.target.Region, w.target.Project, w.uid, &pageSize, maxPages)
}

// HasDefaultGroupForVPC reads the VPC and then checks whether the catalog holds
// its default group within the page budget. It returns an error when the VPC
// read fails or the catalog repeats a group or ends early.
func (c Operations) HasDefaultGroupForVPC(ctx context.Context, region, project, id string, pageSize, maxPages int) (bool, error) {
	watch := c.WatchBinding(region, project, id, nil)
	if _, _, err := watch.Read(ctx, false); err != nil {
		return false, err
	}
	return watch.HasDefaultGroup(ctx, pageSize, maxPages)
}

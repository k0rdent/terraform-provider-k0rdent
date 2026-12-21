package template

import (
	"cmp"
	"context"
	"net/http"
	"regexp"
	"slices"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// Reader reads cluster type catalogs and template snapshots through a generated
// wire client. Policy controls retries and request timeouts.
type Reader struct {
	Wire   k0rdent.ClientInterface
	Policy behavior.RetryPolicy
}

var clusterTypeRoute = k0rdent.Operations["getClusterType"].Route()

// CatalogReader reads one page of the regional cluster type catalog.
type CatalogReader func(context.Context, *k0rdent.ListClusterTypesParams) (k0rdent.ClusterTypePage, error)

// CatalogSelection filters catalog rows by display name pattern, lifecycle
// status, and whether deprecated entries are included.
type CatalogSelection struct {
	DisplayName       *regexp.Regexp
	Status            k0rdent.ClusterTypeVersionStatus
	IncludeDeprecated *bool
}

// Select collects a regional catalog before applying name and status filters.
func (read CatalogReader) Select(ctx context.Context, selection CatalogSelection, pageSize, maxPages, attempts int) ([]k0rdent.ClusterTypeSummary, bool, error) {
	params := k0rdent.ListClusterTypesParams{IncludeDeprecated: selection.IncludeDeprecated}
	if selection.Status != "" && selection.Status != k0rdent.ClusterTypeVersionStatusAvailable {
		params.IncludeDeprecated = new(true)
	}
	rows, stable, err := behavior.ReadStableOffsetPages(pageSize, maxPages, attempts,
		func(row k0rdent.ClusterTypeSummary) string { return optionalText(row.Id) },
		func(offset, limit int32) (behavior.OffsetPage[k0rdent.ClusterTypeSummary], error) {
			params.Offset, params.Limit = &offset, &limit
			page, err := read(ctx, &params)
			return behavior.OffsetPage[k0rdent.ClusterTypeSummary]{Items: page.ClusterTypes, Total: page.TotalCount}, err
		})
	if err != nil {
		return nil, stable, err
	}
	rows = slices.DeleteFunc(rows, func(row k0rdent.ClusterTypeSummary) bool {
		return (selection.DisplayName != nil && !selection.DisplayName.MatchString(row.DisplayName)) ||
			(selection.Status != "" && row.Status != selection.Status)
	})
	slices.SortStableFunc(rows, func(a, b k0rdent.ClusterTypeSummary) int {
		return cmp.Or(cmp.Compare(optionalText(a.Id), optionalText(b.Id)),
			cmp.Compare(optionalText(a.SelfLink), optionalText(b.SelfLink)))
	})
	return rows, stable, nil
}

func optionalText(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// ListClusterTypes reads one page of cluster types in a region. It fails when
// the reply omits the clusterTypes array or points at another cluster type or
// region.
func (c Reader) ListClusterTypes(ctx context.Context, region string, params *k0rdent.ListClusterTypesParams, edits ...k0rdent.RequestEditorFn) (k0rdent.ClusterTypePage, error) {
	const operation = "listClusterTypes"
	// Older servers use includeDeprecated. Keep sending it when callers set it.
	if params != nil && params.IncludeUnavailable == nil && params.IncludeDeprecated != nil && *params.IncludeDeprecated {
		query := *params
		query.IncludeUnavailable = new(true)
		params = &query
	}
	answer, err := behavior.Send(ctx, c.Policy, http.MethodGet, operation, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.ListClusterTypes(ctx, region, params, edits...)
	})
	if err != nil {
		return k0rdent.ClusterTypePage{}, err
	}
	page, err := behavior.Decode[k0rdent.ClusterTypePage](answer, operation, http.StatusOK)
	if err != nil {
		return k0rdent.ClusterTypePage{}, err
	}
	if problem := clusterTypePageProblem(page, region); problem != "" {
		return k0rdent.ClusterTypePage{}, k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, operation, problem)
	}
	return page, nil
}

func clusterTypePageProblem(page k0rdent.ClusterTypePage, region string) string {
	if page.ClusterTypes == nil {
		return "response is missing required array clusterTypes"
	}
	for _, row := range page.ClusterTypes {
		if row.SelfLink == nil {
			continue
		}
		if link, known := clusterTypeRoute.Params(*row.SelfLink); known &&
			(link["region"] != region || (row.Id != nil && *row.Id != "" && link["id"] != *row.Id)) {
			return "response identifies a different cluster type or region"
		}
	}
	return ""
}

// ListClusterTypeVersions reads one page of versions for a cluster type. It
// fails when the reply omits the versions array, mixes paging styles, repeats a
// version, or reports a status the request did not ask for.
func (c Reader) ListClusterTypeVersions(ctx context.Context, region, id string, params *k0rdent.ListClusterTypeVersionsParams, edits ...k0rdent.RequestEditorFn) (k0rdent.ClusterTypeVersionPage, error) {
	const operation = "listClusterTypeVersions"
	answer, err := behavior.Send(ctx, c.Policy, http.MethodGet, operation, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.ListClusterTypeVersions(ctx, region, id, params, edits...)
	})
	if err != nil {
		return k0rdent.ClusterTypeVersionPage{}, err
	}
	page, err := behavior.Decode[k0rdent.ClusterTypeVersionPage](answer, operation, http.StatusOK)
	if err != nil {
		return k0rdent.ClusterTypeVersionPage{}, err
	}
	if problem := versionPageProblem(page, params); problem != "" {
		return k0rdent.ClusterTypeVersionPage{}, k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, operation, problem)
	}
	return page, nil
}

func versionPageProblem(page k0rdent.ClusterTypeVersionPage, params *k0rdent.ListClusterTypeVersionsParams) string {
	if page.Versions == nil {
		return "response is missing required array versions"
	}
	paged := params != nil && (params.Offset != nil || params.Limit != nil || params.IncludeTotal != nil)
	if !paged && (page.Offset != nil || page.Limit != nil || page.TotalCount != nil) {
		return "server returned offset paging metadata for an unpaged version history"
	}
	var status *k0rdent.ClusterTypeVersionStatus
	if params != nil {
		status = params.Status
	}
	return versionRowsProblem(page.Versions, status)
}

func versionRowsProblem(versions []k0rdent.ClusterTypeVersion, status *k0rdent.ClusterTypeVersionStatus) string {
	ids := make(map[uuid.UUID]bool, len(versions))
	numbers := make(map[int32]bool, len(versions))
	for _, version := range versions {
		if status != nil && version.Status != "" && version.Status != *status {
			return "version history includes a row with a different lifecycle status"
		}
		if version.VersionId != nil {
			if ids[*version.VersionId] {
				return "version history repeated cluster type version ID"
			}
			ids[*version.VersionId] = true
		}
		if version.Version != nil {
			if numbers[*version.Version] {
				return "version history repeated cluster type version number"
			}
			numbers[*version.Version] = true
		}
	}
	return ""
}

// VersionDetails pairs a history row with the template details read for it. K0s
// version and self link stay nil for a row without a version ID.
type VersionDetails struct {
	History    k0rdent.ClusterTypeVersion
	K0sVersion *string
	SelfLink   *string
}

// DescribeVersions reads snapshots for matching history entries that have an ID.
// A failed snapshot read invalidates the catalog. The result is sorted oldest first.
func (c Reader) DescribeVersions(ctx context.Context, region, id string, history []k0rdent.ClusterTypeVersion, name *regexp.Regexp) ([]VersionDetails, error) {
	details := make([]VersionDetails, 0, len(history))
	for _, row := range history {
		if name != nil && !name.MatchString(row.DisplayName) {
			continue
		}
		entry := VersionDetails{History: row}
		if row.VersionId != nil {
			snapshot, err := c.ReadHistorySnapshot(ctx, region, id, row)
			if err != nil {
				return nil, err
			}
			entry.K0sVersion = snapshot.K0sVersion()
			entry.SelfLink = snapshot.SelfLink
		}
		details = append(details, entry)
	}
	slices.SortStableFunc(details, func(a, b VersionDetails) int {
		numberA, idA := versionOrder(a.History)
		numberB, idB := versionOrder(b.History)
		return cmp.Or(cmp.Compare(numberA, numberB), cmp.Compare(idA, idB))
	})
	return details, nil
}

func versionOrder(row k0rdent.ClusterTypeVersion) (number int32, id string) {
	if row.Version != nil {
		number = *row.Version
	}
	if row.VersionId != nil {
		id = row.VersionId.String()
	}
	return number, id
}

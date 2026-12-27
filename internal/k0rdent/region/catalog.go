package region

import (
	"context"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// Catalog reads the region catalog through a shared wire client. Wire carries
// the transport and Policy decides which failures are retried.
type Catalog struct {
	Wire   k0rdent.ClientInterface
	Policy behavior.RetryPolicy
}

type observedRegion struct {
	k0rdent.Region
	HostsProjects *bool `json:"hostsProjects"`
}

type observedCatalog struct {
	Regions []observedRegion `json:"regions"`
}

// ListRegions reads the unpaged catalog and requires each region to declare
// whether it hosts projects. Unknown region types remain readable.
func (c Catalog) ListRegions(ctx context.Context, edits ...k0rdent.RequestEditorFn) (k0rdent.RegionPage, error) {
	const operation = "listRegions"
	answer, err := behavior.Send(ctx, c.Policy, http.MethodGet, operation, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.ListRegions(ctx, edits...)
	})
	if err != nil {
		return k0rdent.RegionPage{}, err
	}
	observed, err := behavior.Decode[observedCatalog](answer, operation, http.StatusOK)
	if err != nil {
		return k0rdent.RegionPage{}, err
	}
	if observed.Regions == nil {
		return k0rdent.RegionPage{}, catalogError(answer, operation, "response is missing required array regions")
	}
	page := k0rdent.RegionPage{Regions: make([]k0rdent.Region, 0, len(observed.Regions))}
	for _, row := range observed.Regions {
		if row.Id == "" || row.Type == "" || row.HostsProjects == nil {
			return k0rdent.RegionPage{}, catalogError(answer, operation, "region is missing an id, type, or hostsProjects")
		}
		value := row.Region
		value.HostsProjects = *row.HostsProjects
		page.Regions = append(page.Regions, value)
	}
	return page, nil
}

func catalogError(answer behavior.Response, operation, message string) *k0rdent.APIError {
	failure := k0rdent.NewAPIErrorForOperation(answer.HTTP, answer.Body, operation)
	failure.Message = message
	return failure
}

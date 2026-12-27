package provider

import (
	"fmt"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const regionMismatch = "PROJECT_REGION_MISMATCH"

// Set by regionMismatchTransport inside this process. The platform never sends them.
const (
	mismatchProjectHeader = "X-Provider-Mismatch-Project"
	mismatchAskedHeader   = "X-Provider-Mismatch-Region-Asked"
	mismatchRegionHeader  = "X-Provider-Mismatch-Project-Region"
)

func regionMismatchAdvice(apiErr *k0rdent.APIError) string {
	if apiErr.Header == nil || apiErr.Header.Get(mismatchProjectHeader) == "" {
		return ""
	}
	project, asked := apiErr.Header.Get(mismatchProjectHeader), apiErr.Header.Get(mismatchAskedHeader)
	if region := apiErr.Header.Get(mismatchRegionHeader); region != "" {
		return fmt.Sprintf("Project %q is in region %q, and this request named %q. A project's region "+
			"never changes, so set `region` to %q on this resource, or in the provider block, and plan "+
			"again.", project, region, asked, region)
	}
	return fmt.Sprintf("Project %q is locked to another region than %q, and neither the platform's answer "+
		"nor the project list told the provider which. Read it as `region` from the `%s` data source with "+
		"`organization_id` set. A project's region never changes, so set `region` to it on this resource, "+
		"or in the provider block.", project, asked, ResourceName(projectDataSourceSuffix))
}

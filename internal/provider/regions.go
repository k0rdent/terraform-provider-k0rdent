package provider

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

var regionIDPattern = regexp.MustCompile(k0rdent.ProjectCreateRequestRegionPattern)

func regionIDValidators() []validator.String {
	return []validator.String{
		stringvalidator.LengthBetween(k0rdent.ProjectCreateRequestRegionMinLength, k0rdent.ProjectCreateRequestRegionMaxLength),
		stringvalidator.RegexMatches(regionIDPattern, "must be a region id: lower-case letters, digits and "+
			"hyphens, starting and ending with a letter or digit"),
	}
}

func (m *Meta) regions(ctx context.Context) ([]k0rdent.Region, error) {
	var err error
	rows, _ := m.regionList.get(struct{}{}, func() ([]k0rdent.Region, bool) {
		var got *k0rdent.ListRegionsResponse
		if got, err = m.Client.ListRegionsWithResponse(ctx); err != nil {
			return nil, false
		}
		if got.JSON200 == nil {
			if err = k0rdent.CheckResponse(got.HTTPResponse, got.Body); err == nil {
				err = answeredWithout(got.HTTPResponse, "region list")
			}
			return nil, false
		}
		return got.JSON200.Regions, true
	})
	return rows, err
}

func projectRegionIDs(rows []k0rdent.Region) []string {
	var out []string
	for _, r := range rows {
		if r.HostsProjects {
			out = append(out, r.Id)
		}
	}
	sort.Strings(out)
	return out
}

func whereProjectsGo(ctx context.Context, meta *Meta) string {
	lister := "The `" + ResourceName(regionsDataSourceSuffix) + "` data source lists every region: one " +
		"whose `hosts_projects` is true can hold a project."
	if meta == nil {
		return lister
	}
	rows, err := meta.regions(ctx)
	if err != nil {
		return lister
	}
	ids := projectRegionIDs(rows)
	if len(ids) == 0 {
		return "None of the regions this credential can list holds projects. " + lister
	}
	for i, id := range ids {
		ids[i] = oneLine(id)
	}
	return fmt.Sprintf("Regions that can hold a project: %s. %s", strings.Join(ids, ", "), lister)
}

// A failed catalog read leaves validation to the create API. See ADR 6.
func checkProjectRegion(ctx context.Context, meta *Meta, region string, diags *diag.Diagnostics) {
	if meta == nil {
		return
	}
	rows, err := meta.regions(ctx)
	if err != nil {
		tflog.Debug(ctx, "could not read the region list, so the project's region is left to the create",
			map[string]any{nameRegion: region, nameError: redactDiagnosticText(err.Error())})
		return
	}
	for _, r := range rows {
		if r.Id == region && r.HostsProjects {
			return
		}
	}
	why := "isn't in the region list"
	for _, r := range rows {
		if r.Id == region {
			why = "is listed with `hostsProjects` false"
			if r.Id == globalRegion {
				why += ": on this installation `global` is the control-plane tier alone, and holds no " +
					"compute"
			}
		}
	}
	diags.AddAttributeError(path.Root(nameRegion), "This region can't hold a project",
		redactDiagnosticText(fmt.Sprintf("The platform creates a project only in a region whose `hostsProjects` "+
			"is true, and %q %s. %s", region, why, whereProjectsGo(ctx, meta))))
}

package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	regionapi "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/region"
)

var regionIDPattern = regexp.MustCompile(k0rdent.ProjectCreateRequestRegionPattern)

func regionIDValidators() []validator.String {
	return []validator.String{
		stringvalidator.LengthBetween(k0rdent.ProjectCreateRequestRegionMinLength, k0rdent.ProjectCreateRequestRegionMaxLength),
		stringvalidator.RegexMatches(regionIDPattern, "must be a region id: lower-case letters, digits and "+
			"hyphens, starting and ending with a letter or digit"),
	}
}

func (m *Meta) readRegions(ctx context.Context) (k0rdent.RegionPage, error) {
	scope := struct{ Client regionapi.Catalog }{Client: regionapi.Catalog{Wire: m.Client.ClientInterface}}
	return scope.Client.ListRegions(ctx)
}

func (m *Meta) regions(ctx context.Context) (k0rdent.RegionPage, error) {
	var err error
	page, _ := m.regionList.get(struct{}{}, func() (k0rdent.RegionPage, bool) {
		var reply k0rdent.RegionPage
		reply, err = m.readRegions(ctx)
		return reply, err == nil
	})
	return page, err
}

func whereProjectsGo(ctx context.Context, meta *Meta) string {
	lister := "The `" + ResourceName(regionsDataSourceSuffix) + "` data source lists every region: one " +
		"whose `hosts_projects` is true can hold a project."
	if meta == nil {
		return lister
	}
	page, err := meta.regions(ctx)
	if err != nil {
		return lister
	}
	ids := page.ProjectRegionIDs()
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
	page, err := meta.regions(ctx)
	if err != nil {
		tflog.Debug(ctx, "could not read the region list, so the project's region is left to the create",
			map[string]any{nameRegion: region, nameError: redactDiagnosticText(err.Error())})
		return
	}
	hostsProjects, found := page.ProjectHosting(region)
	if hostsProjects {
		return
	}
	why := "isn't in the region list"
	if found {
		why = "is listed with `hostsProjects` false"
		if region == globalRegion {
			why += ": on this installation `global` is the control-plane tier alone, and holds no compute"
		}
	}
	diags.AddAttributeError(path.Root(nameRegion), "This region can't hold a project",
		redactDiagnosticText(fmt.Sprintf("The platform creates a project only in a region whose `hostsProjects` "+
			"is true, and %q %s. %s", region, why, whereProjectsGo(ctx, meta))))
}

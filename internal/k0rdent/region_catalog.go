package k0rdent

import "slices"

// ProjectRegionIDs returns sorted IDs from the catalog's hostsProjects field.
func (p RegionPage) ProjectRegionIDs() []string {
	ids := []string{}
	for _, r := range p.Regions {
		if r.HostsProjects {
			ids = append(ids, r.Id)
		}
	}
	slices.Sort(ids)
	return ids
}

// ProjectHosting reports whether the named region hosts projects and whether
// it appears in the catalog.
func (p RegionPage) ProjectHosting(id string) (hostsProjects, found bool) {
	for _, r := range p.Regions {
		if r.Id == id {
			if r.HostsProjects {
				return true, true
			}
			found = true
		}
	}
	return false, found
}

package fake

import (
	"net/http"
	"net/url"
	"sort"
)

// orphanInventory compares with the seeds on this fake. It reads the store
// directly, so checking a deleting object cannot finish its teardown.
func (s *state) orphanInventory() http.HandlerFunc {
	seeds := s.inventoryPaths()
	return func(w http.ResponseWriter, _ *http.Request) {
		paths := make([]string, 0)
		for path := range s.inventoryPaths() {
			if !seeds[path] {
				paths = append(paths, path)
			}
		}
		sort.Strings(paths)
		writeJSON(w, http.StatusOK, map[string]any{"paths": paths})
	}
}

func (s *state) inventoryPaths() map[string]bool {
	paths := map[string]bool{}
	s.mu.Lock()
	for sc, o := range s.scopes {
		base := projectPath(sc.region, sc.project)
		inventoryRows(paths, o.clusters, base+"/compute/clusters/")
		inventoryRows(paths, o.groups, base+"/compute/instance-groups/")
		inventoryRows(paths, o.networks, base+"/networking/networks/")
		inventoryChildRows(paths, o.subnets, base+"/networking/networks/", "/subnets/")
		inventoryRows(paths, o.vpcs, base+"/networking/vpcs/")
		inventoryRows(paths, o.groupsSec, base+"/networking/security-groups/")
		inventoryChildRows(paths, o.peerings, base+"/networking/vpcs/", "/peerings/")
		inventoryRows(paths, o.fileStores, base+"/storage/file-stores/")
		inventoryRows(paths, o.webhooks, "/v1/regions/global/notifications/webhooks/")
		// SSH key lookups are a cache of the fake's projections of submitted
		// public keys. They have no create or delete API of their own here.
		for key, project := range o.projects {
			paths[orgPath(project.org)+"/projects/"+url.PathEscape(key.id)] = true
		}
		for key, account := range o.serviceAccounts {
			paths[orgPath(account.org)+"/iam/service-accounts/"+url.PathEscape(key.id)] = true
		}
		for key := range o.credentials {
			org := "<missing-organization>"
			if account := o.serviceAccounts[at{id: key.parent}]; account != nil {
				org = account.org
			}
			paths[orgPath(org)+"/iam/service-accounts/"+url.PathEscape(key.parent)+"/credentials/"+url.PathEscape(key.id)] = true
		}
	}
	s.mu.Unlock()

	s.catalogMu.RLock()
	for _, ct := range s.catalog {
		base := clusterTypePath(projectRegion, url.PathEscape(ct.id))
		paths[base] = true
		for _, version := range ct.versions {
			paths[base+"/versions/"+url.PathEscape(version.versionID)] = true
		}
	}
	s.catalogMu.RUnlock()
	return paths
}

func inventoryRows[T row](paths map[string]bool, rows table[T], prefix string) {
	for key := range rows {
		paths[prefix+url.PathEscape(key.id)] = true
	}
}

func inventoryChildRows[T row](paths map[string]bool, rows table[T], prefix, child string) {
	for key := range rows {
		paths[prefix+url.PathEscape(key.parent)+child+url.PathEscape(key.id)] = true
	}
}

package cluster

import (
	"cmp"
	"slices"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// VersionHistory is an unordered list of cluster type versions as the catalog
// reports them.
type VersionHistory []k0rdent.ClusterTypeVersion

// VersionIndex looks up history rows by version ID. It is built by
// VersionHistory.ByID.
type VersionIndex struct {
	versions map[string]k0rdent.ClusterTypeVersion
}

// ByID indexes the history rows with a UUID and an ordinal.
func (h VersionHistory) ByID() VersionIndex {
	index := make(map[string]k0rdent.ClusterTypeVersion, len(h))
	for _, version := range h {
		if version.VersionId != nil && version.Version != nil {
			index[version.VersionId.String()] = version
		}
	}
	return VersionIndex{versions: index}
}

// Get returns the history row with the given version ID and reports whether it
// was found.
func (h VersionIndex) Get(id string) (k0rdent.ClusterTypeVersion, bool) {
	version, ok := h.versions[id]
	return version, ok
}

// AvailableSteps returns the available versions after from through to, oldest first.
func (h VersionIndex) AvailableSteps(from, to int32) []k0rdent.ClusterTypeVersion {
	var steps []k0rdent.ClusterTypeVersion
	for _, version := range h.versions {
		if n := *version.Version; n > from && n <= to && version.Status == k0rdent.ClusterTypeVersionStatusAvailable {
			steps = append(steps, version)
		}
	}
	slices.SortFunc(steps, func(a, b k0rdent.ClusterTypeVersion) int { return cmp.Compare(*a.Version, *b.Version) })
	return steps
}

// LatestAvailableID returns the ID of the highest-numbered available version.
// A version without a number or ID cannot be selected.
func (h VersionHistory) LatestAvailableID() string {
	best, id := int32(-1), ""
	for _, version := range h {
		if version.Status != k0rdent.ClusterTypeVersionStatusAvailable || version.Version == nil || version.VersionId == nil {
			continue
		}
		if *version.Version > best {
			best, id = *version.Version, version.VersionId.String()
		}
	}
	return id
}

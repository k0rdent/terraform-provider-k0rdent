package provider

import (
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type clusterTarget struct {
	region  k0rdent.RegionPathParam
	project k0rdent.ProjectPathParam
}

func scopedImportID(target clusterTarget) func(string) string {
	return func(id string) string { return target.region + "/" + target.project + "/" + id }
}

func nestedScopedImportID(target clusterTarget, parent string) func(string) string {
	return func(id string) string {
		return target.region + "/" + target.project + "/" + parent + "/" + id
	}
}

// placeOf names an object by its kind, scope and ID. A create knows it before it
// knows the UID of what's there.
func placeOf(kind string, target clusterTarget, parent, id string) string {
	return strings.Join([]string{kind, target.region, target.project, parent, id}, "/")
}

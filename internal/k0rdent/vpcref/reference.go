// Package vpcref resolves VPC IDs and API self links to scoped identities.
package vpcref

import (
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// Reference is a VPC identity within one region and project.
type Reference struct {
	Region  string
	Project string
	ID      string
}

var vpcRoute = k0rdent.Operations["getVPC"].Route()

// ParseReference reads a VPC self link into a Reference. It reports false when
// the link does not match the VPC detail route.
func ParseReference(link string) (Reference, bool) {
	params, ok := vpcRoute.Params(link)
	if !ok {
		return Reference{}, false
	}
	return Reference{Region: params["region"], Project: params["project"], ID: params["id"]}, true
}

// MatchesLink reports whether the link names this same VPC. An unparseable
// link never matches.
func (r Reference) MatchesLink(link string) bool {
	other, ok := ParseReference(link)
	return ok && r == other
}

// InScope reports whether the VPC lives in the given region and project.
func (r Reference) InScope(region, project string) bool {
	return r.Region == region && r.Project == project
}

// SameReference compares a pair of VPC IDs or links within the supplied scope.
// Identical strings match even when they cannot be parsed as links.
func SameReference(region, project, first, second string) bool {
	if first == second {
		return true
	}
	a, okA := ResolveReference(region, project, first)
	b, okB := ResolveReference(region, project, second)
	return okA && okB && a == b
}

// ResolveReference turns a VPC ID or link into a Reference within the given
// scope. It reports false when the value cannot be resolved, which lets callers
// treat an unfamiliar string as no observation.
func ResolveReference(region, project, ref string) (Reference, bool) {
	return ParseReference(ReferenceURI(region, project, ref))
}

// ReferenceURI expands a local ID to an API link and preserves an existing link.
func ReferenceURI(region, project, ref string) string {
	if strings.Contains(ref, "/") {
		return ref
	}
	return (Reference{Region: region, Project: project, ID: ref}).APIPath()
}

// APIPath returns the region and project qualified path for the VPC.
func (r Reference) APIPath() string {
	return vpcRoute.Path(map[string]string{"region": r.Region, "project": r.Project, "id": r.ID})
}

package provider

import (
	"strings"
	"testing"
)

// A selfLink on a project-scoped object has to name the requested region and
// project, not merely avoid naming another one.
func TestASelfLinkMustNameTheRequestedScope(t *testing.T) {
	scoped := clusterTarget{region: "us-texas-1", project: "proj-a"}
	for _, tc := range []struct {
		name, link string
		target     clusterTarget
		refused    string
	}{
		{name: "full path", target: scoped,
			link: "/v1/regions/us-texas-1/projects/proj-a/compute/clusters/c1"},
		{name: "nested object", target: scoped,
			link: "/v1/regions/us-texas-1/projects/proj-a/networking/networks/n1/subnets/c1"},
		{name: "no selfLink", target: scoped},
		{name: "bare ID", target: scoped, link: "/c1", refused: "does not name the requested region and project"},
		{name: "no project", target: scoped,
			link: "/v1/regions/us-texas-1/compute/clusters/c1", refused: "does not name the requested region and project"},
		{name: "no region", target: scoped,
			link: "/v1/projects/proj-a/compute/clusters/c1", refused: "does not name the requested region and project"},
		{name: "region and project apart", target: scoped,
			link: "/v1/regions/us-texas-1/x/projects/proj-a/compute/clusters/c1", refused: "does not name the requested region and project"},
		{name: "another project", target: scoped,
			link: "/v1/regions/us-texas-1/projects/proj-b/compute/clusters/c1", refused: "names another region or project"},
		// A project is scoped by itself and lives under an organization.
		{name: "project", target: clusterTarget{project: "c1"},
			link: "/v1/regions/global/organizations/my-org/projects/c1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := wireOwner{SelfLink: tc.link}.scope(tc.target, "c1")
			switch {
			case tc.refused == "" && err != nil:
				t.Errorf("scope(%q) = %v, want it accepted", tc.link, err)
			case tc.refused != "" && (err == nil || !strings.Contains(err.Error(), tc.refused)):
				t.Errorf("scope(%q) = %v, want %q", tc.link, err, tc.refused)
			}
		})
	}
}

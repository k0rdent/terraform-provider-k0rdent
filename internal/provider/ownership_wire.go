package provider

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	sdk "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
)

type wireOwner struct {
	ID, UID, Region, RegionID, Project, ProjectID, OrganizationID, SelfLink, State, Status string
	Tags                                                                                   map[string]any
}

func (w wireOwner) proof() tagProof {
	return proofFor(createTokenOfFreeform(&w.Tags), ownershipReceipt(&w.Tags))
}

func conflicts(actual, want string) bool { return actual != "" && want != "" && actual != want }

// The resolved GET route also identifies the collection and any parent
// resource. A matching basename alone is insufficient for nested objects.
func (w wireOwner) checkRoute(resp *http.Response) error {
	if w.SelfLink == "" || resp == nil || resp.Request == nil || resp.Request.URL == nil {
		return nil
	}
	link, err := url.Parse(w.SelfLink)
	if err != nil || !strings.HasPrefix(link.Path, "/") || !strings.HasSuffix(resp.Request.URL.Path, link.Path) {
		return errors.New("the selfLink does not match the requested resource path")
	}
	return nil
}

const regionsSegment, projectsSegment = "regions", "projects"

func (w wireOwner) scope(t clusterTarget, id string) error {
	if conflicts(w.Region, t.region) || conflicts(w.RegionID, t.region) || conflicts(w.Project, t.project) || conflicts(w.ProjectID, t.project) {
		return errors.New("the returned region or project conflicts with the requested scope")
	}
	return checkOwnerSelfLink(w.SelfLink, t, id)
}

func checkOwnerSelfLink(selfLink string, t clusterTarget, id string) error {
	if selfLink == "" {
		return nil
	}
	link, err := url.Parse(selfLink)
	if err != nil || link.RawQuery != "" || link.Fragment != "" || strings.Contains(link.Path, "//") {
		return errors.New("invalid resource selfLink")
	}
	parts := strings.Split(strings.Trim(link.Path, "/"), "/")
	if parts[len(parts)-1] != id {
		return errors.New("the selfLink names another ID")
	}
	for i, part := range parts[:len(parts)-1] {
		if part == regionsSegment && conflicts(parts[i+1], t.region) || part == projectsSegment && conflicts(parts[i+1], t.project) {
			return errors.New("the selfLink names another region or project")
		}
	}
	if t.region != "" && t.project != "" && !namesScope(parts[:len(parts)-1], t) {
		return errors.New("the selfLink does not name the requested region and project")
	}
	return nil
}

// namesScope reports whether a project-scoped selfLink's parent path holds
// regions/<region>/projects/<project>. A selfLink that omits either one can't
// show the object is in the requested scope.
func namesScope(parents []string, t clusterTarget) bool {
	for i := 0; i+3 < len(parents); i++ {
		if parents[i] == regionsSegment && parents[i+1] == t.region && parents[i+2] == projectsSegment && parents[i+3] == t.project {
			return true
		}
	}
	return false
}

type tagProof struct{ Token, Receipt string }

func proofFor(token, receipt string) tagProof {
	return tagProof{receiptDigest(token), receiptDigest(receipt)}
}

func createTokenTag() string {
	return sdk.CreateTokenTag
}

func createTokenOfFreeform(tags *map[string]any) string {
	if tags == nil {
		return ""
	}
	if s, ok := (*tags)[createTokenTag()].(string); ok {
		return s
	}
	return ""
}

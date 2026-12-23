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

func (w wireOwner) scope(t clusterTarget, id string) error {
	if conflicts(w.Region, t.region) || conflicts(w.RegionID, t.region) || conflicts(w.Project, t.project) || conflicts(w.ProjectID, t.project) {
		return errors.New("the returned region or project conflicts with the requested scope")
	}
	if w.SelfLink == "" {
		return nil
	}
	link, err := url.Parse(w.SelfLink)
	if err != nil || link.RawQuery != "" || link.Fragment != "" || strings.Contains(link.Path, "//") {
		return errors.New("invalid resource selfLink")
	}
	parts := strings.Split(strings.Trim(link.Path, "/"), "/")
	if parts[len(parts)-1] != id {
		return errors.New("the selfLink names another ID")
	}
	for i, part := range parts[:len(parts)-1] {
		if part == "regions" && conflicts(parts[i+1], t.region) || part == "projects" && conflicts(parts[i+1], t.project) {
			return errors.New("the selfLink names another region or project")
		}
	}
	return nil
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

package provider

import (
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/tools/schemadocs"
)

func checkEffectiveSecurityGroupsRelatedPages(t *testing.T) {
	relatedPages := relatedPagesForTest(t)
	docEffectiveSecurityGroupsMerged := mergedSecurityGroupsLink(t, relatedPages)
	if !strings.Contains(docEffectiveSecurityGroupsMerged, "desired") || strings.Contains(docEffectiveSecurityGroupsMerged, "actually filter") {
		t.Errorf("related-page description claims observed enforcement: %s", docEffectiveSecurityGroupsMerged)
	}
	for page, links := range relatedPages {
		for _, link := range links {
			if strings.Contains(link.Why, "actually filter") {
				t.Errorf("related-page link from %s claims observed enforcement: %s", page, link.Why)
			}
		}
	}
}

func checkDirectVPCBindingLinks(t *testing.T) {
	t.Helper()
	relatedPages := relatedPagesForTest(t)
	docEffectiveSecurityGroupsMerged := mergedSecurityGroupsLink(t, relatedPages)
	if !strings.Contains(docEffectiveSecurityGroupsMerged, "object kind") {
		t.Errorf("generic related link is not qualified by object kind: %s", docEffectiveSecurityGroupsMerged)
	}
	for _, page := range []string{"resources/vpc_security_groups", "data-sources/vpcs"} {
		for _, link := range relatedPages[page] {
			if link.Page == "data-sources/effective_security_groups" && !strings.Contains(link.Why, "direct VPC bindings") {
				t.Errorf("link from %s does not limit its claim to direct VPC bindings: %s", page, link.Why)
			}
		}
	}
}

func TestReviewRelatedLinksDescribeDirectVPCBindings(t *testing.T) {
	checkDirectVPCBindingLinks(t)
	relatedPages := relatedPagesForTest(t)
	docEffectiveSecurityGroupsMerged := mergedSecurityGroupsLink(t, relatedPages)
	if !strings.Contains(docEffectiveSecurityGroupsMerged, "desired") || strings.Contains(docEffectiveSecurityGroupsMerged, "actually filter") {
		t.Errorf("related-page description claims observed enforcement: %s", docEffectiveSecurityGroupsMerged)
	}
	for page, links := range relatedPages {
		for _, link := range links {
			if strings.Contains(link.Why, "actually filter") {
				t.Errorf("related-page link from %s claims observed enforcement: %s", page, link.Why)
			}
		}
	}
}

func mergedSecurityGroupsLink(t *testing.T, links map[string][]schemadocs.RelatedLink) string {
	t.Helper()
	const target = "data-sources/effective_security_groups"
	var why string
	for _, page := range []string{"resources/security_group", "data-sources/security_group", "data-sources/security_groups"} {
		found := false
		for _, link := range links[page] {
			if link.Page != target {
				continue
			}
			if why != "" && link.Why != why {
				t.Errorf("%s describes the merged groups differently: %s", page, link.Why)
			}
			why, found = link.Why, true
		}
		if !found {
			t.Errorf("%s does not link to %s", page, target)
		}
	}
	return why
}

package provider

import (
	"strings"
	"testing"
)

func TestKnownLimitationsExplainsLegacyClusterTags(t *testing.T) {
	guide := upgradeGuideSection(t, "../../docs/guides/known-limitations.md", "- **Two states.**")
	if !strings.Contains(guide, "v0.1.0 generated these unprefixed tags") {
		t.Error("the sharing warning does not explain where legacy cluster tags come from")
	}
}

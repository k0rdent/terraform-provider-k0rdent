package provider

import (
	"strings"
	"testing"
)

func TestKnownLimitationsExplainsOtherStatesTokenWarning(t *testing.T) {
	guide := upgradeGuideSection(t, "../../docs/guides/known-limitations.md", "Another state can also import your cluster")
	for _, want := range []string{"taint", "`-replace`", "`-refresh=false`"} {
		if !strings.Contains(guide, want) {
			t.Errorf("the other state's token paragraph omits %q", want)
		}
	}
}

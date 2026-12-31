package provider

import (
	"os"
	"strings"
	"testing"
)

func TestUpgradeRollbackGuideAddressesLostUID(t *testing.T) {
	guide := upgradeGuideSection(t, "../../docs/guides/upgrade-to-1-0.md", "### Roll back to v0.1.0 with create tokens")
	for _, want := range []string{"loses its UID", "terraform state rm '<address>'", "[import](import.md)"} {
		if !strings.Contains(guide, want) {
			t.Errorf("rollback instructions omit %q", want)
		}
	}
}

func upgradeGuideSection(t *testing.T, guide, start string) string {
	t.Helper()
	body, err := os.ReadFile(guide)
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(body), start)
	if !ok {
		t.Fatalf("%s is missing %q", guide, start)
	}
	section, _, _ = strings.Cut(section, "\n- **")
	section, _, _ = strings.Cut(section, "\n## ")
	return section
}

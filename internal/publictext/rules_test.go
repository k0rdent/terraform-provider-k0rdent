package publictext

import (
	"testing"
	"testing/fstest"
)

func TestHasMatchAppliesReleaseNoteRules(t *testing.T) {
	t.Parallel()
	name, err := HashLine([]string{"name", "i", "Merrow"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := fstest.MapFS{
		DenyFile:   {Data: []byte("sample:i:\\bclosed-lab\\b\n")},
		hashedFile: {Data: []byte(name + "\n")},
		AllowFile:  {Data: []byte("^other-page$:^[Cc]losed-lab$\n")},
	}
	rules, err := Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		label, text string
		want        bool
	}{
		{"release-notes", "The lab window ended.", false},
		{"release-notes", "Used a CLOSED-LAB slot.", true},
		{"release-notes", "Approved by merrow.", true},
		{"release-notes", "The merrowfield slot was skipped.", false},
		{"other-page", "Used a Closed-lab slot.", false},
	} {
		if got := rules.HasMatch(tc.label, tc.text); got != tc.want {
			t.Errorf("HasMatch(%q, %q) = %t, want %t", tc.label, tc.text, got, tc.want)
		}
	}
}

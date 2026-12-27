package provider

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

type laterTagCase struct {
	name                 string
	tag, refresh, edited bool
}

// A row from an earlier version has a UID and an object without a create token.
// A token that turns up on the object later doesn't change whose it is.
func TestATokenAddedLaterLeavesTheRowItsObject(t *testing.T) {
	for _, tc := range []laterTagCase{
		{name: "unchanged"},
		{name: "destroy", tag: true},
		{name: "destroy after a refresh", tag: true, refresh: true},
		{name: "edit after a refresh", tag: true, refresh: true, edited: true},
	} {
		t.Run(tc.name, func(t *testing.T) { checkLaterTag(t, tc) })
	}
}

func checkLaterTag(t *testing.T, tc laterTagCase) {
	t.Helper()
	p, r, state, private := legacyFixture(t, "network", "match")
	p.setField("tags", map[string]any{})
	state, private = r.read(state, private)
	watchLegacyWrites(t, p)
	if tc.tag {
		p.setField("tags", map[string]any{createTokenTag(): "added later"})
	}
	if tc.refresh {
		fresh, saved := r.read(state, private)
		if !fresh.Equal(state) || privateUID(t, saved) != identityHeld {
			t.Fatal("the refresh changed the row")
		}
		state, private = fresh, saved
	}
	if tc.edited {
		r.config = withValues(t, r.config, map[string]tftypes.Value{"display_name": str("edited")})
		got := r.apply(t.Context(), state, r.plan(state, private))
		if errs := diagnosticErrors(got.diags); len(errs) != 0 || p.sent(http.MethodPatch, "") != 1 {
			t.Fatalf("the edit sent %d changes: %v", p.sent(http.MethodPatch, ""), errs)
		}
		if tags := lastPatchedTags(t, p); tags != nil && tags[createTokenTag()] != "added later" {
			t.Errorf("the edit sent tags %v, want the live create token kept", tags)
		}
		state, private = got.state, got.private
	}
	gone := r.destroy(state, private)
	if errs := diagnosticErrors(gone.diags); len(errs) != 0 || !gone.state.IsNull() || p.sent(http.MethodDelete, "") != 1 {
		t.Fatalf("the destroy sent %d deletes: %v", p.sent(http.MethodDelete, ""), errs)
	}
}

// lastPatchedTags is the tag map the platform holds after an update, or nil for
// an update that sent none.
func lastPatchedTags(t *testing.T, p *slowPlatform) map[string]any {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	raw, err := json.Marshal(p.body["tags"])
	if err != nil {
		t.Fatal(err)
	}
	var tags map[string]any
	if err := json.Unmarshal(raw, &tags); err != nil {
		t.Fatal(err)
	}
	return tags
}

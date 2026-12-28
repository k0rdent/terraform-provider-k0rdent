package provider

import (
	"maps"
	"net/http"
	"reflect"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// tagsTakeover is a takeover of a group with tags that something else gave it.
type tagsTakeover struct {
	name string
	// had holds the group's tags before takeover, excluding the create token.
	// has holds the tags afterwards.
	had, has map[string]any
	// now is the configuration, and defaults the provider's default tags.
	now, defaults map[string]any
}

func tagsTakeovers() []tagsTakeover {
	freeform := func(more map[string]any) map[string]any {
		out := map[string]any{"priority": 7.5, "nested": map[string]any{"list": []any{1.0, true, nil}}}
		maps.Copy(out, more)
		return out
	}
	return []tagsTakeover{
		{name: "left out", had: freeform(map[string]any{"team": "blue"}), has: freeform(map[string]any{"team": "blue"}),
			now: map[string]any{nameDescription: "new"}},
		{name: "left out, new default tag", had: freeform(map[string]any{"team": "blue"}), defaults: map[string]any{"cost": "7"},
			has: freeform(map[string]any{"team": "blue", "cost": "7"})},
		{name: "left out, other default value", had: freeform(map[string]any{"team": "blue", "cost": "6"}), defaults: map[string]any{"cost": "7"},
			has: freeform(map[string]any{"team": "blue", "cost": "7"})},
		{name: "configured", had: freeform(map[string]any{"team": "blue", "old": "x"}), now: map[string]any{"tags": map[string]any{"team": "red"}},
			has: freeform(map[string]any{"team": "red"})},
		{name: "configured, no other string", had: freeform(nil), now: map[string]any{"tags": map[string]any{"team": "red"}},
			has: freeform(map[string]any{"team": "red"})},
		{name: "configured under the same key", had: map[string]any{"priority": 7.5}, now: map[string]any{"tags": map[string]any{"priority": "high"}},
			has: map[string]any{"priority": "high"}},
		{name: "empty", had: freeform(map[string]any{"team": "blue"}), now: map[string]any{"tags": map[string]any{}},
			has: freeform(nil)},
	}
}

// TestASecurityGroupTakeoverKeepsTagsThatAreNotStrings checks that replacing
// the tag map preserves non-string JSON values and the existing token.
// Terraform's map shows only strings.
func TestASecurityGroupTakeoverKeepsTagsThatAreNotStrings(t *testing.T) {
	t.Parallel()
	for _, c := range tagsTakeovers() {
		for by, proof := range takeoverProofs(ownership.SecurityGroup) {
			t.Run(c.name+"/"+by, func(t *testing.T) {
				t.Parallel()
				w := foundAgain(t, ownership.SecurityGroup, proof, nil, c.now)
				w.defaults = c.defaults
				token := w.tags()[createTokenTag()]
				if token == nil {
					t.Fatal("the group has no create token")
				}
				with := func(tags map[string]any) map[string]any {
					out := maps.Clone(tags)
					out[createTokenTag()] = token
					return out
				}
				w.p.must(http.MethodPatch, w.path(), map[string]any{"tags": with(c.had)})
				w.p.await(w.path(), settledState)
				if got := w.tags(); !reflect.DeepEqual(got, with(c.had)) {
					t.Fatalf("the group starts with %v, want %v", got, with(c.had))
				}
				w.applies()
				if got := w.sent(); got != "update" {
					t.Errorf("the takeover sent %q", got)
				}
				sent, changed := w.p.patched["tags"]
				if changed != !reflect.DeepEqual(c.had, c.has) || changed && !reflect.DeepEqual(sent, any(with(c.has))) {
					t.Errorf("the update has the tags %v, want %v", sent, with(c.has))
				}
				if got := w.tags(); !reflect.DeepEqual(got, with(c.has)) {
					t.Errorf("the group has %v after the takeover, want %v", got, with(c.has))
				}
				w.keeps(w.uid)

				// An ordinary update keeps them as well.
				w.set(map[string]any{"tags": map[string]any{"team": "green"}})
				w.applies()
				left := map[string]any{"team": "green"}
				maps.Copy(left, c.defaults)
				for key, v := range c.has {
					if _, text := v.(string); !text {
						left[key] = v
					}
				}
				if got := w.tags(); !reflect.DeepEqual(got, with(left)) {
					t.Errorf("the group has %v after an ordinary update, want %v", got, with(left))
				}
				w.keeps(w.uid)
				w.settled()
			})
		}
	}
}

// tags are all the tags the platform has for the object.
func (w *ownedWorld) tags() map[string]any {
	w.t.Helper()
	tags, ok := w.live()["tags"].(map[string]any)
	if !ok {
		w.t.Fatalf("the platform shows the tags %v", w.live()["tags"])
	}
	return tags
}

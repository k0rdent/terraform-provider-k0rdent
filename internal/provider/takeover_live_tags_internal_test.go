package provider

import (
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestAccOwnership_LateTakeoverWithLiveTagsNeedsANewPlan(t *testing.T) {
	cli := cliUnderTest(t)
	for _, kind := range []string{ownership.Network, ownership.SecurityGroup} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			w := start(t, kind, ownership.NoRow, ownership.Absent, ownership.TokenProof)
			w.cli, w.defaults = cli, map[string]any{"cost": "7"}
			w.p.first = func(path string, body map[string]any) {
				earlier := maps.Clone(body)
				sent, ok := body["tags"].(map[string]any)
				if !ok {
					t.Fatalf("the create has no tags: %v", body)
				}
				tags := maps.Clone(sent)
				tags["team"] = "blue"
				earlier["tags"] = tags
				w.p.must(http.MethodPost, path, earlier)
			}
			out := w.step()
			if len(out.planErrs) != 0 || out.row != nil || w.sent() != "create" ||
				!strings.Contains(strings.Join(out.applyErrs, "\n"), "Make a new plan") {
				t.Fatalf("late takeover errors %q %q, row present %t, writes %q", out.planErrs, out.applyErrs, out.row != nil, w.sent())
			}
			if got := w.tagsLeft(); !reflect.DeepEqual(got, map[string]any{"cost": "7", "team": "blue"}) {
				t.Fatalf("late takeover changed the platform tags to %v", got)
			}
			retry := w.step()
			if retry.failed() || retry.row == nil || w.sent() != "" {
				t.Fatalf("retry errors %q %q, row present %t, writes %q", retry.planErrs, retry.applyErrs, retry.row != nil, w.sent())
			}
		})
	}
}

func TestAccOwnership_TakeoverRecordsLiveTagsWithDefaultTags(t *testing.T) {
	cli := cliUnderTest(t)
	for _, kind := range []string{ownership.Network, ownership.SecurityGroup} {
		for by, proof := range takeoverProofs(kind) {
			t.Run(kind+"/"+by, func(t *testing.T) {
				t.Parallel()
				w := foundAgain(t, kind, proof, tagged(map[string]any{"team": "blue"}), nil)
				w.cli, w.defaults = cli, map[string]any{"cost": "7"}
				c := w.onTheCLI()
				out := c.apply(t.Context(), nil)
				if out.failed() || out.row == nil || w.sent() != "update" {
					t.Fatalf("takeover errors %q %q, row present %t, writes %q", out.planErrs, out.applyErrs, out.row != nil, w.sent())
				}
				want := map[string]any{"team": "blue", "cost": "7"}
				var state map[string]tftypes.Value
				if err := out.row.value.As(&state); err != nil {
					t.Fatal(err)
				}
				if got := plainValue(t, state[tagsAllAttribute]); !reflect.DeepEqual(got, want) {
					t.Errorf("takeover recorded tags_all %v, want %v", got, want)
				}
				if got := w.tagsLeft(); !reflect.DeepEqual(got, want) {
					t.Errorf("platform tags %v, want %v", got, want)
				}
				w.p.forget()
				for _, refresh := range []string{"-refresh=true", "-refresh=false"} {
					errs, _, action := c.run(t.Context(), "plan", refresh)
					if len(errs) > 0 || action != coreUpdate || w.sent() != "" {
						t.Errorf("plan %s gave %q, errors %q, writes %q", refresh, action, errs, w.sent())
					}
				}
			})
		}
	}
}

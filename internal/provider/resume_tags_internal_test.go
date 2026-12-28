package provider

import (
	"net/http"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const (
	initialTagOwner = "pipeline"
	updatedTagOwner = "release"
)

type resumeTagFixture struct {
	platform    *slowPlatform
	run         *protocolRun
	endpoint    string
	prior       tftypes.Value
	private     []byte
	wantCreates int
}

func resumeOwnerDefaults(owner string) tftypes.Value {
	if owner == "" {
		return tfTags(nil)
	}
	return tfTags(map[string]string{"owner": owner})
}

func resumeTeamTags(owner string) tftypes.Value {
	tags := map[string]string{"team": "ml"}
	if owner != "" {
		tags["owner"] = owner
	}
	return tfTags(tags)
}

func (w *resumeTagFixture) configure(t *testing.T, defaults tftypes.Value) {
	t.Helper()
	_, obj := providerSchema(t)
	config := configWith(t, obj, map[string]tftypes.Value{
		"endpoint": str(w.endpoint), "region": str("test"), "project": str("test"),
		"poll_interval": str("5ms"), defaultTagsAttribute: defaults,
	})
	dv, err := tfprotov6.NewDynamicValue(obj, config.Raw)
	if err != nil {
		t.Fatal(err)
	}
	w.run.configureWith(func() {
		t.Helper()
		resp, err := w.run.ps.ConfigureProvider(t.Context(), &tfprotov6.ConfigureProviderRequest{Config: &dv})
		if err != nil {
			t.Fatal(err)
		}
		if errs := diagnosticErrors(resp.Diagnostics); len(errs) > 0 {
			t.Fatal(errs)
		}
	})
}

func newResumeTagFixture(t *testing.T, kind, owner string) *resumeTagFixture {
	t.Helper()
	p, r := resumableRunWithTimeouts(t, kind, nil)
	w := &resumeTagFixture{platform: p, run: r, endpoint: p.serve().URL}
	w.configure(t, resumeOwnerDefaults(owner))
	r.config = withValues(t, r.config, map[string]tftypes.Value{"tags": resumeTeamTags("")})
	return w
}

func (w *resumeTagFixture) create(t *testing.T) applied {
	t.Helper()
	w.wantCreates = 1
	null := tftypes.NewValue(w.run.obj, nil)
	return interruptApplyAfterReads(w.run, w.platform, null, w.run.plan(null, nil), 1)
}

func unknownResumeTags() tftypes.Value {
	return tftypes.NewValue(tftypes.Map{ElementType: tftypes.String}, tftypes.UnknownValue)
}

func (w *resumeTagFixture) checkWrites(t *testing.T, patches int) {
	t.Helper()
	for method, want := range map[string]int{http.MethodPost: w.wantCreates, http.MethodPatch: patches, http.MethodDelete: 0, http.MethodPut: 0} {
		if got := w.platform.sent(method, ""); got != want {
			t.Errorf("got %d %s requests, want %d", got, method, want)
		}
	}
}

func checkResumeTags(t *testing.T, state tftypes.Value, owner string) {
	t.Helper()
	if got := recoveryValue(t, state, "tags"); !got.Equal(resumeTeamTags("")) {
		t.Errorf("configured tags changed to %s", got)
	}
	if got, want := recoveryValue(t, state, tagsAllAttribute), resumeTeamTags(owner); !got.Equal(want) {
		t.Errorf("tags_all = %s, want %s", got, want)
	}
}

func checkResumeTagPatch(t *testing.T, body map[string]any, confirmed bool) {
	t.Helper()
	if !confirmed || body["state"] != "active" {
		t.Error("PATCH preceded the first GET that confirmed active state")
	}
	// slowPlatform copies the PATCH tags into the response before this hook.
	tags, ok := body["tags"].(map[string]any)
	if !ok || tags["owner"] != updatedTagOwner || tags["team"] != "ml" {
		t.Error("PATCH failed to preserve the configured tag and apply the new default")
	}
}

func (w *resumeTagFixture) checkConvergence(t *testing.T, got applied, owner string) {
	t.Helper()
	checkResumeTags(t, got.state, owner)
	fresh, private := w.run.read(got.state, got.private)
	checkResumeTags(t, fresh, owner)
	next := w.run.plan(fresh, private)
	if len(next.replace) != 0 || !next.state.Equal(fresh) {
		t.Errorf("one apply left a diff, refreshed tags_all = %s, next tags_all = %s", recoveryValue(t, fresh, tagsAllAttribute), recoveryValue(t, next.state, tagsAllAttribute))
	}
}

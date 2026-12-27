package provider

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// The platform answers the list of projects one row at a time, so in a busy
// organization it changes during every read of it. A leftover that is there the
// whole time is still named, at plan and at apply.
func TestALeftoverIsNamedWhileTheListOfProjectsChanges(t *testing.T) {
	t.Parallel()
	w := start(t, ownership.Project, ownership.NoRow, ownership.Leftover, ownership.NoProof)
	left := w.uid
	var reads atomic.Int32
	w.p.gate = func(path string) {
		if path != "/v1/regions/global/projects" {
			return
		}
		// Another run makes a project before every third row.
		if n := reads.Add(1); n%3 == 2 {
			w.p.call(http.MethodPost, ownedProjects, map[string]any{"id": fmt.Sprintf("other-%d", n), nameRegion: formalRegion})
		}
	}
	done := w.apply()
	if done.failed() {
		t.Fatalf("the apply failed: %q %q", done.planErrs, done.applyErrs)
	}
	for phase, warnings := range map[string][]string{"plan": done.planWarns, "apply": done.applyWarn} {
		if !strings.Contains(strings.Join(warnings, "\n"), adoptLine(left)) {
			t.Errorf("the %s doesn't name the leftover after %d reads: %q", phase, reads.Load(), warnings)
		}
	}
}

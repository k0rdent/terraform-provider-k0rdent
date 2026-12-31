//go:build unix

package acceptance

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestAccAddressDelete_TargetHidesTheOtherRow destroys a with `-target` while b
// holds the same object, and again after `terraform state rm` took b out. Terraform
// never visits b, so the provider gets the same requests in both runs. In the
// second run the delete has to go through, so the provider can't refuse it in
// the first. The object b holds is deleted, as the guide says.
func TestAccAddressDelete_TargetHidesTheOtherRow(t *testing.T) {
	fakeOnly(t, "it traces a targeted destroy against the fake")
	t.Parallel()
	sent := map[string][]string{}
	for _, scenario := range []string{"shared", "sole"} {
		t.Run(scenario, func(t *testing.T) {
			id := "acc-address-delete-target-" + scenario
			kind := orderedRowKinds(id)[0]
			r, _, _ := holdTwice(t, kind, id)
			a, b := kind.resource+".a", kind.resource+".b"
			if scenario == "sole" {
				r.c.must("state", "rm", b)
			}
			log := filepath.Join(t.TempDir(), "core.log")
			r.c.addEnv("TF_LOG_CORE", "TRACE")
			r.c.addEnv("TF_LOG_PATH", log)

			before := len(r.recorder.snapshot())
			plan := r.c.must("plan", "-destroy", "-target="+a, "-out=target.tfplan", serialRows)
			mustSay(t, "the targeted plan", plan, a+" will be destroyed", "1 to destroy")
			if strings.Contains(plan, sharedGoesWarning) {
				t.Fatalf("the provider saw both rows in the targeted plan:\n%s", plan)
			}
			r.c.must("apply", serialRows, "target.tfplan")
			for _, req := range r.recorder.snapshot()[before:] {
				if !strings.HasSuffix(req.path, "/auth/token") {
					sent[scenario] = append(sent[scenario], req.method+" "+strings.ReplaceAll(req.path, r.id, "<id>"))
				}
			}
			r.requireDeletes(1)
			trace, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			mustSay(t, "the destroy graph", string(trace), `vertex "`+a+` (destroy)": starting visit`)
			// Only the walk that validates the configuration visits b. It sends
			// the provider b's configuration, which is the same in both runs, and
			// no state.
			var visits []string
			for line := range strings.Lines(string(trace)) {
				_, rest, found := strings.Cut(line, `vertex "`+b)
				if found && strings.Contains(rest, "starting visit") && !strings.Contains(rest, ".NodeValidatableResource)") {
					visits = append(visits, rest)
				}
			}
			if len(visits) > 0 {
				t.Fatalf("Terraform visited %s beyond validation in the targeted run: %q", b, visits)
			}
			if scenario == "shared" {
				r.requireBoundUID(b, r.uid)
			}
			t.Logf("%s: Terraform planned and deleted %s, and only validated %s. The provider sent %v, and the object is gone.", scenario, a, b, sent[scenario])
		})
	}
	if !slices.Equal(sent["shared"], sent["sole"]) {
		t.Fatalf("the provider sent %v with b in the state and %v without it", sent["shared"], sent["sole"])
	}
}

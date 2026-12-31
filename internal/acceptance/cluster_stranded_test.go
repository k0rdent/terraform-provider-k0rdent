package acceptance

import (
	"fmt"
	"strings"
	"testing"
)

const (
	strandedPlan  = "which an earlier apply kept"
	adoptsAnother = "  adopt_only = true\n" + replacesLast
)

// strandedCluster is a cluster whose `adopt_only` replacement looked for another
// one. That apply kept it, in a row that is only planned for deletion.
func strandedCluster(t *testing.T, id string, found bool, apply ...string) *doubted {
	t.Helper()
	d := &doubted{builtCluster: newBuiltCluster(t, id)}
	d.failAfter(neverFails)
	d.config(id, "")
	d.must(apply...)
	d.uid, d.otherUID = fakeUID(t, d.path), fakeUID(t, d.other())
	if found {
		seedCluster(t, strings.TrimSuffix(clusterAPIPath(""), "/"), id+"-new", "", outcomeToken, "active")
	}
	d.must("taint", clusterAddr)
	d.config(id+"-new", adoptsAnother)
	out := d.refused("was not deleted", apply...)
	mustSay(t, "the first apply", out, fmt.Sprintf("The next apply deletes cluster %q with the UID %s", id, d.uid), "terraform state rm '<address>'", `adopt_uid = "`+d.uid+`"`)
	return d
}

// warned plans the delete of the kept cluster, which has to say so.
func (d *doubted) warned(args ...string) {
	d.t.Helper()
	out := d.must(append([]string{"plan"}, args...)...)
	d.kept(out)
	mustSay(d.t, "the plan", out, fmt.Sprintf("This plan deletes cluster %q, %s", d.id, strandedPlan), d.uid,
		"To keep the cluster, don't apply this plan", "terraform state rm '<address>'", `adopt_uid = "`+d.uid+`"`)
	if n := strings.Count(out, strandedPlan); n != 1 {
		d.t.Fatalf("the plan warns %d times, want once:\n%s", n, out)
	}
}

// The plan after an `adopt_only` apply that kept a cluster of another `id` says
// that it deletes that cluster. The steps in the warning keep it, and a destroy
// still works.
func TestAccCluster_APlanSaysThatItDeletesAStrandedCluster(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it seeds a cluster")
	ends := map[string]func(d *doubted, found bool, apply []string){
		"kept": func(d *doubted, found bool, apply []string) {
			d.kept(d.must("apply", "-refresh-only", "-auto-approve"))
			d.warned()
			noWrites := d.sendsNothingTo(d.path)
			d.must("state", "rm", clusterAddr)
			d.config(d.id, adoptsAnother+fmt.Sprintf("  adopt_uid = %q\n", d.uid))
			d.kept(d.must(apply...))
			noWrites("taking the same cluster back into state")
			mustNotSay(d.t, "the next plan", d.must("plan"), strandedPlan)
			if found {
				fakeUID(d.t, clusterAPIPath(d.id+"-new"))
			} else {
				d.requireGone(clusterAPIPath(d.id + "-new"))
			}
			d.config(d.id, "")
			d.kept(d.must(apply...))
			d.must("plan", "-detailed-exitcode")
			d.must("destroy", "-auto-approve")
		},
		"deleted": func(d *doubted, found bool, apply []string) {
			if !found {
				d.refused("it found no other cluster to record", apply...)
				d.warned()
				d.config(d.id+"-new", replacesLast)
			}
			d.must(apply...)
			d.requireGone(d.path)
			if got := fakeUID(d.t, d.other()); got != d.otherUID {
				d.t.Fatalf("the other cluster is %q, want %q", got, d.otherUID)
			}
			mustNotSay(d.t, "the next plan", d.must("plan", "-detailed-exitcode"), strandedPlan)
			d.must("destroy", "-auto-approve")
		},
		"destroyed": func(d *doubted, _ bool, _ []string) {
			d.must("destroy", "-auto-approve")
		},
		"destroyed without a refresh": func(d *doubted, _ bool, _ []string) {
			d.warned("-destroy", "-refresh=false")
			d.must("destroy", "-auto-approve", "-refresh=false")
		},
	}
	for end, follow := range ends {
		for _, found := range []bool{true, false} {
			for worker, apply := range workers {
				t.Run(fmt.Sprintf("%s, other found %t%s", end, found, worker), func(t *testing.T) {
					t.Parallel()
					id := fmt.Sprintf("acc-strand-%d-%t-%d", len(end), found, len(apply))
					d := strandedCluster(t, id, found, apply...)
					d.warned()
					follow(d, found, apply)
					d.requireGone(d.path)
					d.requireGone(d.other())
					requireNoManagedState(t, d.cliRun)
				})
			}
		}
	}
}

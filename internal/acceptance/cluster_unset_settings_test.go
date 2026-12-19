package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// clusterRaceConfig is clusterGroupsConfig's cluster with extra lines in it
// and its worker pool set to fields.
func clusterRaceConfig(name, groups, extra, fields string) string {
	return strings.Replace(clusterGroupsConfig(name, headVersionRef, groups), "  cluster_type",
		fmt.Sprintf("  %s\n  node_pool = { %q = { %s } }\n  cluster_type", extra, accWorkerPool, fields), 1)
}

type liveClusterSettings struct {
	SecurityGroups []string
	Storage        struct{ CeilingGiB int64 }
}

func readClusterSettings(t *testing.T, name string) liveClusterSettings {
	t.Helper()
	var got liveClusterSettings
	_, body, err := readFake(clusterAPIPath(name))
	if err == nil {
		err = json.Unmarshal(body, &got)
	}
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// raceSavedPlan saves a plan for after, sends body with edit as another
// client would, applies the saved plan and returns the writes it sent.
func (p *poolRun) raceSavedPlan(after, body string, edit func(name, body string) error) []string {
	p.t.Helper()
	p.config(after)
	p.must("plan", "-out=race.tfplan")
	if err := edit(p.name, body); err != nil {
		p.t.Fatal(err)
	}
	return p.must("apply", "race.tfplan")
}

func (p *poolRun) expectPlan(when string, want int) {
	p.t.Helper()
	if code, out, _ := p.command("plan", "-detailed-exitcode"); code != want {
		p.t.Errorf("%s: the plan exited %d, want %d:\n%s", when, code, want, out)
	}
}

func sentField(writes []string, field string) []string {
	return slices.DeleteFunc(slices.Clone(writes), func(w string) bool {
		return !strings.HasPrefix(w, http.MethodPatch) || !strings.Contains(w, `"`+field+`"`)
	})
}

func newRaceRun(t *testing.T, name, before string) *poolRun {
	t.Helper()
	p := newPoolRun(t, name)
	t.Cleanup(func() {
		// The configuration may no longer say the cluster uses the groups.
		p.must("destroy", "-target="+clusterAddr, "-auto-approve")
		p.must("destroy", "-auto-approve")
	})
	p.config(before)
	p.must("apply", "-auto-approve")
	return p
}

// A security group list the plan doesn't change is left as another client set
// it, whether the configuration leaves the attribute out or repeats it.
func TestAccCluster_SecurityGroupsChangedAfterPlan(t *testing.T) {
	t.Parallel()
	const one, two, labeled = "node_count = 1", "node_count = 2", `node_count = 1, labels = { role = "web" }`
	for _, tc := range []struct {
		name, before, planned, fields, live string
		want                                []string
		nextPlan                            int
	}{
		{"scale-attached", "", "", two, `["%s-sg-a"]`, []string{"-sg-a"}, 0},
		{"labels-attached", "", "", labeled, `["%s-sg-a"]`, []string{"-sg-a"}, 0},
		{"removed-detached", groupsAB, "", two, `[]`, nil, 0},
		{"kept-detached", groupsAB, groupsAB, two, `[]`, nil, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "acc-sg-" + tc.name
			p := newRaceRun(t, name, clusterRaceConfig(name, tc.before, "", one))
			live := strings.ReplaceAll(tc.live, "%s", name)
			writes := p.raceSavedPlan(clusterRaceConfig(name, tc.planned, "", tc.fields), `{"securityGroups":`+live+`}`, changePoolMetadataOutOfBand)
			if sent := sentField(writes, "securityGroups"); len(sent) != 0 {
				t.Errorf("the apply sent security groups the plan didn't change: %v", sent)
			}
			var want []string
			for _, suffix := range tc.want {
				want = append(want, name+suffix)
			}
			if got := readClusterSettings(t, name).SecurityGroups; !slices.Equal(got, want) {
				t.Errorf("the cluster holds %v, want %v", got, want)
			}
			p.expectPlan("after the apply", tc.nextPlan)
			if tc.nextPlan == 0 {
				return
			}
			p.must("apply", "-auto-approve")
			if got, want := readClusterSettings(t, name).SecurityGroups, []string{name + "-sg-a", name + "-sg-b"}; !slices.Equal(got, want) {
				t.Errorf("the next apply left %v, want the configured %v", got, want)
			}
			p.expectPlan("after the drift is corrected", 0)
		})
	}
}

// A planned change to the list is still sent when the live list moved too,
// and one another client already made isn't sent again.
func TestAccCluster_SecurityGroupsPlannedChangeAfterDrift(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		live string
		sent int
	}{
		"acc-sg-moved": {`["%s-sg-b"]`, 1},
		"acc-sg-made":  {`["%s-sg-a","%s-sg-b"]`, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newRaceRun(t, name, clusterRaceConfig(name, "[]", "", "node_count = 1"))
			writes := p.raceSavedPlan(clusterRaceConfig(name, groupsAB, "", "node_count = 2"),
				`{"securityGroups":`+strings.ReplaceAll(tc.live, "%s", name)+`}`, changePoolMetadataOutOfBand)
			if sent := sentField(writes, "securityGroups"); len(sent) != tc.sent {
				t.Errorf("the apply sent %v, want %d security group writes", sent, tc.sent)
			}
			if got, want := readClusterSettings(t, name).SecurityGroups, []string{name + "-sg-a", name + "-sg-b"}; !slices.Equal(got, want) {
				t.Errorf("the cluster holds %v, want %v", got, want)
			}
			p.expectPlan("after the apply", 0)
		})
	}
}

// A ceiling the configuration leaves out never blocks another change, even
// when someone raises it after the plan.
func TestAccCluster_StorageCeilingLeftOutRaisedAfterPlan(t *testing.T) {
	t.Parallel()
	const name = "acc-storage-left-out"
	p := newRaceRun(t, name, clusterRaceConfig(name, "", "storage_ceiling_gib = 100", "node_count = 1"))
	writes := p.raceSavedPlan(clusterRaceConfig(name, "", "", "node_count = 2"), `{"storage":{"ceilingGiB":200}}`,
		func(name, body string) error { return patchFake(clusterAPIPath(name), body) })
	if sent := sentField(writes, "storage"); len(sent) != 0 {
		t.Errorf("the apply sent a storage ceiling the configuration leaves out: %v", sent)
	}
	if got := readClusterSettings(t, name).Storage.CeilingGiB; got != 200 {
		t.Errorf("the ceiling is %d GiB, want the 200 set outside Terraform", got)
	}
	p.expectPlan("after the apply", 0)
}

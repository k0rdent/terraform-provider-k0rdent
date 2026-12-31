package acceptance

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// lostBinding drops the answer to the next POST that sets the groups of one VPC.
type lostBinding struct {
	path string

	mu      sync.Mutex
	drop    bool
	unsent  bool // the POST never reaches the platform
	posts   int
	dropped int
}

func (l *lostBinding) arm(unsent bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.drop, l.unsent, l.posts, l.dropped = true, unsent, 0, 0
}

func (l *lostBinding) counts() (posts, dropped int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.posts, l.dropped
}

// lose reports whether to drop the connection now, before or after the POST is sent.
func (l *lostBinding) lose(sent bool, req *http.Request) bool {
	if req.Method != http.MethodPost || req.URL.Path != l.path {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !sent {
		l.posts++
	}
	if !l.drop || l.unsent == sent {
		return false
	}
	l.drop = false
	l.dropped++
	return true
}

func (l *lostBinding) intercept(w http.ResponseWriter, req *http.Request) bool {
	if !l.lose(false, req) {
		return false
	}
	dropConnection(w)
	return true
}

func (l *lostBinding) modify(resp *http.Response) error {
	if l.lose(true, resp.Request) {
		return dropAnswer(resp)
	}
	return nil
}

func vpcGroups(t *testing.T, vpc string) []string {
	t.Helper()
	status, body, err := readFake(projectAPIPath("/networking/vpcs/" + vpc))
	if err != nil || status != http.StatusOK {
		t.Fatalf("reading %s answered %d: %v", vpc, status, err)
	}
	var row struct {
		SecurityGroups []string `json:"securityGroups"`
	}
	if err := json.Unmarshal(body, &row); err != nil {
		t.Fatal(err)
	}
	return row.SecurityGroups
}

// The platform took the list and its answer was lost. The VPC shows the list,
// so the binding is recorded. If the VPC doesn't show it, the apply fails.
func TestAccVPC_SecurityGroupsLostAnswer(t *testing.T) {
	fakeOnly(t, "it drops the platform's answers")
	t.Parallel()
	for name, tc := range map[string]struct {
		before, attach bool // an existing binding with the group, and the list to set
		unsent         bool
	}{
		"create":         {attach: true},
		"create-default": {},
		"update":         {before: true},
		"create-unsent":  {attach: true, unsent: true},
		"update-unsent":  {before: true, unsent: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			id := "acc-lostbind-" + name
			l := &lostBinding{path: projectAPIPath("/networking/vpcs/vpc-" + id)}
			c := newCLIRun(t)
			c.destroyOnCleanup()
			proxyClusterRequests(t, c, l.modify, l.intercept)
			beside := strings.NewReplacer(`"test"`, `"beside"`, ".test", ".beside").Replace(vpcBindingConfig(id+"-b", id+"-b-sg", true))
			config := func(attach bool) string { return beside + vpcBindingConfig(id, id+"-sg", attach) }
			if tc.before {
				c.write(config(true))
			} else {
				c.write(beside + vpcOwnerConfig(id) + securityGroupConfig(id+"-sg", false))
			}
			c.must("apply", "-auto-approve")
			other := vpcGroups(t, "vpc-"+id+"-b")

			l.arm(tc.unsent)
			c.write(config(tc.attach))
			out, code := c.runCode("apply", "-auto-approve")
			posts, dropped := l.counts()
			if posts != 1 || dropped != 1 {
				t.Fatalf("%d writes and %d dropped, want 1 and 1:\n%s", posts, dropped, out)
			}
			if tc.unsent {
				if code == 0 || !strings.Contains(out, "Could not attach the security groups to the VPC") {
					t.Fatalf("exit %d after a write that never arrived:\n%s", code, out)
				}
				c.must("apply", "-auto-approve")
			} else if code != 0 {
				t.Fatalf("exit %d although the platform took the list:\n%s", code, out)
			}
			c.must("plan", "-detailed-exitcode")
			if got := vpcGroups(t, "vpc-"+id); slices.Contains(got, id+"-sg") != tc.attach || len(got) != 1 {
				t.Errorf("the VPC holds %v", got)
			}
			if got := vpcGroups(t, "vpc-"+id+"-b"); !slices.Equal(got, other) || len(got) != 1 {
				t.Errorf("the VPC beside it held %v and holds %v", other, got)
			}
			c.must("destroy", "-auto-approve")
		})
	}
}

// Looking for a lost write ends with the operation's own time.
func TestAccVPC_SecurityGroupsLostAnswerKeepsTheTimeout(t *testing.T) {
	fakeOnly(t, "it drops the platform's answers")
	t.Parallel()
	const id = "acc-lostbind-timeout"
	l := &lostBinding{path: projectAPIPath("/networking/vpcs/vpc-" + id)}
	c := newCLIRun(t)
	c.destroyOnCleanup()
	proxyClusterRequests(t, c, l.modify, l.intercept)
	c.write(vpcOwnerConfig(id) + securityGroupConfig(id+"-sg", false))
	c.must("apply", "-auto-approve")
	before := vpcGroups(t, "vpc-"+id)

	l.arm(true)
	bound := vpcBindingConfig(id, id+"-sg", true)
	c.write(inLast(bound, "  timeouts {\n    create = \"5s\"\n  }\n"))
	start := time.Now()
	out, code := c.runCode("apply", "-auto-approve")
	if took := time.Since(start); code != 1 || took > createLook {
		t.Fatalf("exit %d after %s, want 1 soon after 5s:\n%s", code, took, out)
	}
	mustSay(t, "apply", out, "Could not attach the security groups to the VPC")
	if got := vpcGroups(t, "vpc-"+id); !slices.Equal(got, before) {
		t.Errorf("the VPC held %v and holds %v", before, got)
	}
	c.write(bound)
	c.must("apply", "-auto-approve")
	c.must("plan", "-detailed-exitcode")
	c.must("destroy", "-auto-approve")
}

// createLook is the provider's longest look for an unseen write.
const createLook = time.Minute

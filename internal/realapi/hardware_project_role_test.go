//go:build unix

package realapi

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// reservedStandIn is a landscape whose credential is scoped to one project and
// whose three servers are reserved for its organization. A server that a delete
// returns is wiped before it's free. The platform accepts a create without a
// free server and fails the cluster afterwards, so the stand-in reports any
// growth that the free servers don't cover.
type reservedStandIn struct {
	*workloadStandIn
	wipe           int // how many readings of the Machines a returned server takes
	wiping, left   int64
	taken, refused []string
	early          []string // deletes and cancels of what was still being created
	hold           time.Duration
	holdUntil      time.Time // until then a cluster reads as creating, hold after its create
	followed       bool      // the provider has read the cluster since it got the answer to its create
}

const reservedServers = 3

func newReservedStandIn(t *testing.T, sc *scenario, workerMax int) *reservedStandIn {
	t.Helper()
	sc.prepare(t)
	sc.clusterType = "walkthrough-reserved"
	seedHardwareWorkers(t, sc, 0, workerMax)
	upstream, err := url.Parse(sc.landURL)
	if err != nil {
		t.Fatal(err)
	}
	s := &reservedStandIn{workloadStandIn: &workloadStandIn{t: t, upstream: upstream}, wipe: 3}
	land := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(land.Close)
	sc.landURL, sc.host = land.URL, strings.TrimPrefix(land.URL, "http://")

	kubectl, err := exec.LookPath("kubectl")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(sc.dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
*/machines) exec curl -fsS '%s/reserved-machines' ;;
*"get deploy"*) echo registry.example.com/k0r-api:v1.3.0-rc.5 ;;
*) exec '%s' "$@" ;;
esac
`, land.URL, kubectl)
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	sc.extra = map[string]string{"PATH": bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		poolcapacity.SourceSetting: poolcapacity.OrgMachines, "REAL_API_KUBE_CONTEXT": "fixture",
		"REAL_API_NODE_BUDGET": "3", "REAL_API_CAPACITY_POOLS": "fixture/gpu=3", "REAL_API_CAPACITY_WAIT": "60",
		"REAL_API_NODE_WAIT": "20", "REAL_API_LEFTOVER_WAIT": "20"}
	return s
}

// organizationRead is what a role on one project doesn't cover.
var organizationRead = regexp.MustCompile(`^/v1/regions/global/organizations/[^/]+(/quota|/iam/roles|/projects/[^/]+/quota)?$`)

func (s *reservedStandIn) serve(rw http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/reserved-machines":
		rw.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(rw, s.machines())
	case organizationRead.MatchString(r.URL.Path):
		s.mu.Lock()
		s.refused = append(s.refused, r.Method+" "+r.URL.Path)
		s.mu.Unlock()
		writeObject(rw, http.StatusForbidden, map[string]any{"error": map[string]any{"code": http.StatusForbidden, "message": "refused by the stand-in"}})
	default:
		s.mu.Lock()
		before := s.held
		s.mu.Unlock()
		s.noteEarlyDelete(r)
		proxy := &httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) { p.SetURL(s.upstream) }}
		held := r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/compute/clusters") && s.creating()
		if held {
			r.Header.Del("Accept-Encoding")
			proxy.ModifyResponse = readsAsCreating
		}
		proxy.ServeHTTP(rw, r)
		if held && serverHolder.MatchString(r.URL.Path) && strings.Contains(r.UserAgent(), "terraform-provider-k0rdent") {
			s.mu.Lock()
			s.followed = true
			s.mu.Unlock()
		}
		if strings.Contains(r.URL.Path, "/projects/demo/compute/") {
			if s.hold > 0 && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/clusters") {
				s.holdCreate(r)
			}
			s.count(r)
			s.settleServers(r, before)
		}
	}
}

// holdCreate starts the hold. The fake finishes a create only on reads of the
// cluster itself, and a stopped run reads lists, so the reads are made here.
func (s *reservedStandIn) holdCreate(r *http.Request) {
	s.mu.Lock()
	s.holdUntil = time.Now().Add(s.hold)
	s.mu.Unlock()
	token, list := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), s.upstream.String()+r.URL.Path
	_, body, err := call(token, http.MethodGet, list, nil)
	if err != nil {
		s.t.Errorf("listing the clusters after a create: %v", err)
		return
	}
	clusters, err := rows(body, "clusters")
	if err != nil {
		s.t.Errorf("listing the clusters after a create: %v", err)
		return
	}
	for _, cluster := range clusters {
		id := fmt.Sprint(cluster["id"])
		if !testwait.Within(context.WithoutCancel(r.Context()), time.Minute, 50*time.Millisecond, func(context.Context) bool {
			_, one, err := call(token, http.MethodGet, list+"/"+id, nil)
			return err == nil && strings.Contains(string(one), `"state":"active"`)
		}) {
			s.t.Errorf("the fake never finished creating cluster %s", id)
		}
	}
}

func (s *reservedStandIn) creating() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Now().Before(s.holdUntil)
}

func readsAsCreating(resp *http.Response) error {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	body = bytes.ReplaceAll(body, []byte(`"state":"active"`), []byte(`"state":"creating"`))
	resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return nil
}

var serverHolder = regexp.MustCompile(`^/v1/regions/[^/]+/projects/demo/compute/(clusters|instance-groups)/[^/]+`)

func (s *reservedStandIn) noteEarlyDelete(r *http.Request) {
	object := serverHolder.FindString(r.URL.Path)
	if object == "" || r.Method != http.MethodDelete && !strings.HasSuffix(r.URL.Path, "/cancel") {
		return
	}
	status, body, err := call(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), http.MethodGet, s.upstream.String()+object, nil)
	if err != nil || status != http.StatusOK {
		return // already gone
	}
	if strings.Contains(string(body), `"state":"creating"`) || strings.Contains(object, "/clusters/") && s.creating() {
		s.mu.Lock()
		s.early = append(s.early, r.Method+" "+r.URL.Path)
		s.mu.Unlock()
	}
}

// checkRunStoppedWhileCreating stops a run while its first cluster is being
// created. The cleanup has to wait for the cluster before it deletes it.
func checkRunStoppedWhileCreating(t *testing.T, sc *scenario) {
	t.Helper()
	s := newReservedStandIn(t, sc, 32)
	s.hold = 90 * time.Second
	sc.run(t)
	sc.waitFor(sc.out, "real/full-everything-apply started")
	if !testwait.Within(t.Context(), 5*time.Minute, 200*time.Millisecond, func(context.Context) bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.followed
	}) {
		t.Fatalf("the run never created a cluster and read it again:\n%s", sc.output())
	}
	if err := sc.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := sc.wait(); code != 143 {
		t.Errorf("a stopped run exited %d, want 143:\n%s", code, sc.output())
	}
	sc.says("is still being created or updated. Its destroy waits up to")
	sc.cleanedUp()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.early) != 0 {
		t.Errorf("the run deleted what was still being created: %v", s.early)
	}
}

// settleServers moves the servers of a delete to the wipe, and notes a growth
// that the free ones didn't cover.
func (s *reservedStandIn) settleServers(r *http.Request, before int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch more := s.held - before; {
	case more < 0:
		s.wiping, s.left = s.wiping-more, int64(s.wipe)
	case more > 0 && before+s.wiping+more > reservedServers:
		s.taken = append(s.taken, fmt.Sprintf("%s %s took %d with %d of %d in use and %d being wiped",
			r.Method, r.URL.Path, more, before, reservedServers, s.wiping))
	}
}

func (s *reservedStandIn) machines() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.left > 0 {
		if s.left--; s.left == 0 {
			s.wiping = 0
		}
	}
	var items []string
	for i := range int64(reservedServers) {
		state := `"phase":"Ready"`
		if i < s.held {
			state = `"phase":"InUse","instanceId":"in-use"`
		} else if i < s.held+s.wiping {
			state = `"phase":"Ready","instanceTypeId":"old-type"`
		}
		items = append(items, fmt.Sprintf(`{"metadata":{"name":"server-%d"},"spec":{"labels":{"k0rdent.io/org_pool":"org-demo"},%s}}`, i, state))
	}
	return `{"kind":"MachineList","apiVersion":"nico.mirantis.com/v1alpha1","metadata":{"resourceVersion":"10"},"items":[` + strings.Join(items, ",") + `]}`
}

// checkProjectRoleRun runs what a release runs with a role on one project: no
// read of the organization, and no server asked for before one is free.
func checkProjectRoleRun(t *testing.T, sc *scenario) {
	t.Helper()
	s := newReservedStandIn(t, sc, 32)
	sc.run(t)
	if code := sc.wait(); code != 0 {
		t.Errorf("a run with a role on one project exited %d:\n%s", code, sc.output())
	}
	s.check(t, sc)
}

// checkOneWorkerRun runs it on a cluster type that allows one worker. The pool is
// emptied and grown back, and the new Node gets every check of a second worker.
func checkOneWorkerRun(t *testing.T, sc *scenario) {
	t.Helper()
	s := newReservedStandIn(t, sc, 1)
	sc.run(t)
	if code := sc.wait(); code != 0 {
		t.Errorf("a run with one worker at most exited %d:\n%s", code, sc.output())
	}
	s.check(t, sc)
	for _, side := range []string{"fake", "real"} {
		for _, step := range []string{"update-nodes", "cleared-taint", "empty-apply", "empty-replan", "empty-state", "empty-nodes", "grow-apply", "grow-replan", "grow-state", "grow-nodes", "node-local"} {
			sc.passed(side + "/full-everything-pool-" + step)
		}
	}
	sc.passed("real/" + growServers)
	sc.says(`PASS +real/full-everything-pool-empty-nodes .*Nodes \[\]`, `PASS +real/full-everything-pool-grow-nodes .*grow: 0 of 1 observed Nodes retained their UID, 0 still register`,
		`PASS +real/full-everything-pool-grow-worker .*worker workers grew from 0 to 1 with control-plane at one`)
	if record := readText(sc.record); !strings.Contains(record, "0 to 1, because no worker pool can hold two nodes") {
		t.Errorf("the record doesn't name the growth:\n%s", record)
	}
}

func (s *reservedStandIn) check(t *testing.T, sc *scenario) {
	t.Helper()
	s.mu.Lock()
	refused, taken, early := s.refused, s.taken, s.early
	s.mu.Unlock()
	if len(refused) != 0 {
		t.Errorf("the run read the organization: %v", refused)
	}
	if len(early) != 0 {
		t.Errorf("the run deleted what was still being created: %v", early)
	}
	if len(taken) != 0 {
		t.Errorf("the run asked for servers that weren't free:\n%s", strings.Join(taken, "\n"))
	}
	for _, side := range []string{"fake", "real"} {
		for _, step := range []string{"look", fullEverything + applyStepSuffix, workerApply} {
			// full/ doesn't declare the variable that keeps look/ off the organization.
			log := sc.read(side, step+".log")
			if log == "" || strings.Contains(log, "undeclared") || strings.Contains(log, "read_organization") {
				t.Errorf("%s/%s says something about the variable, or has no log:\n%s", side, step, log)
			}
		}
	}
	sc.passed("real/look", "real/full-everything-apply", "real/full-everything-replan", "real/pool-metadata-apply", "fake drift", "record")
	sc.leftNothing()
	s.serversStayedWithin(t, reservedServers)
}

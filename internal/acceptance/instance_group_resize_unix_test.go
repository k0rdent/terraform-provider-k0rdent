//go:build unix

package acceptance

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// serverHost is one host of serverGroup.
type serverHost struct{ id, uid, state string }

type serverPool struct {
	desired int
	hosts   []serverHost
}

// serverGroup simulates one group in the v1.3.2 compute service. Each write to
// the group row updates updatedAt. Only a scale or correction changes
// desiredCount. Counts come from the hosts. The fake still creates and deletes
// the group.
type serverGroup struct {
	t                   *testing.T
	mu                  sync.Mutex
	on                  bool
	name, state, reason string
	exec                string
	rev, ops, reads     int
	pools               map[string]*serverPool
	settle              func(*serverGroup) // runs when the operation in flight ends
	onScale             func(*serverGroup) // outcome of the next admitted scale
	preScale            func(*serverGroup, http.ResponseWriter) bool
	display             string
	hold                bool // the operation in flight doesn't end
	touchAfter          int  // active reads until the row is written once more
	omit                int  // active reads that answer without live counts
	writes              []string
	path, hosts, gUID   string
	poolUIDs            map[string]string
}

func (g *serverGroup) touch() {
	g.rev++
}

func (g *serverGroup) add(pool string, n int, state string) {
	for range n {
		u := uuid.NewString()
		g.pools[pool].hosts = append(g.pools[pool].hosts, serverHost{"inst-" + strings.ReplaceAll(u, "-", ""), u, state})
	}
}

func (g *serverGroup) start(settle func(*serverGroup)) {
	g.ops++
	g.state, g.reason, g.exec, g.reads, g.settle = "updating", "", fmt.Sprintf("op-%d", g.ops), 0, settle
	g.touch()
}

func (g *serverGroup) finish() {
	g.state = "active"
	g.touch()
	if s := g.settle; s != nil {
		g.settle = nil
		s(g)
	}
}

func (g *serverGroup) overlay(row map[string]any, counts bool) {
	row["updatedAt"] = time.Date(2026, 9, 21, 0, 1, 0, 0, time.UTC).Add(time.Duration(g.rev) * time.Second).Format(time.RFC3339Nano)
	row["state"] = g.state
	delete(row, "executionId")
	delete(row, "stateReason")
	if g.state != "active" {
		row["executionId"] = g.exec
	}
	if g.reason != "" {
		row["stateReason"], row["stateMessage"], row["statusReason"] = g.reason, "the operation failed", "the operation failed"
	}
	if g.display != "" {
		row["displayName"] = g.display
	}
	pools, _ := fixtureRows(g.t, row, "nodePools")
	for _, p := range pools {
		pool, ok := g.pools[fmt.Sprint(p["nodePool"])]
		if !ok {
			g.t.Errorf("the fake answered an unknown pool: %v", p)
			continue
		}
		ready, not := 0, 0
		for _, h := range pool.hosts {
			if h.state == "running" {
				ready++
			} else {
				not++
			}
		}
		p["desiredCount"], p["readyCount"], p["notReadyCount"] = pool.desired, ready, not
		if !counts || (g.state == "active" && g.omit > 0) {
			delete(p, "readyCount")
			delete(p, "notReadyCount")
		}
	}
}

func (g *serverGroup) hostRow(pool string, h serverHost) map[string]any {
	return map[string]any{
		"id": h.id, "uid": h.uid, "nodePool": pool, "nodePoolUuid": g.poolUIDs[pool], "serverSlug": "srv-" + h.uid[:8],
		"state": h.state, "createdAt": "2026-01-01T00:00:00Z", "selfLink": g.hosts + "/" + h.id, "inventory": map[string]any{},
		"instanceGroupId": g.name, "instanceGroupUuid": g.gUID, "health": map[string]any{"state": "healthy"}, "networkConfiguration": []any{},
	}
}

func (g *serverGroup) refuse(w http.ResponseWriter, code int, reason, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	writeAcceptanceFixture(g.t, w, map[string]any{"error": map[string]any{"code": code, "message": message,
		"details": []any{map[string]any{"reason": reason, "message": message}}}})
}

func (g *serverGroup) answer(w http.ResponseWriter, counts bool) {
	_, raw := sendFake(g.t, http.MethodGet, g.path, "")
	var row map[string]any
	if err := json.Unmarshal(raw, &row); err != nil {
		g.t.Errorf("fake group: %v %s", err, raw)
	}
	g.overlay(row, counts)
	writeAcceptanceFixture(g.t, w, row)
}

func (g *serverGroup) serve(w http.ResponseWriter, r *http.Request) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.on {
		return false
	}
	switch {
	case r.Method == http.MethodPatch && r.URL.Path == g.path:
		g.display = "" // the fake keeps the metadata from here
		g.touch()
		return false
	case r.Method == http.MethodDelete && r.URL.Path == g.path:
		g.writes = append(g.writes, "DELETE")
		g.on = false
		return false
	case r.Method == http.MethodGet && r.URL.Path == g.path:
		if g.state == "updating" && !g.hold {
			if g.reads++; g.reads > 3 {
				g.finish()
			}
		}
		g.answer(w, true)
		if g.state == "active" && g.omit > 0 {
			g.omit--
		}
		if g.state == "active" && g.touchAfter > 0 {
			if g.touchAfter--; g.touchAfter == 0 {
				g.touch()
			}
		}
		return true
	case r.Method == http.MethodPost && r.URL.Path == g.path+"/scale":
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			g.t.Errorf("read the scale: %v", err)
		}
		g.writes = append(g.writes, string(raw))
		g.scale(w, raw)
		return true
	case r.Method == http.MethodGet && r.URL.Path == g.hosts:
		rows := []any{}
		for id, p := range g.pools {
			for _, h := range p.hosts {
				rows = append(rows, g.hostRow(id, h))
			}
		}
		writeAcceptanceFixture(g.t, w, map[string]any{"instances": rows})
		return true
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, g.hosts+"/"):
		for id, p := range g.pools {
			for _, h := range p.hosts {
				if strings.HasSuffix(r.URL.Path, h.id) {
					writeAcceptanceFixture(g.t, w, g.hostRow(id, h))
					return true
				}
			}
		}
		g.refuse(w, http.StatusGone, "GONE", "deleted")
		return true
	}
	return false
}

func (g *serverGroup) scale(w http.ResponseWriter, raw []byte) {
	if f := g.preScale; f != nil {
		if f(g, w) {
			return
		}
	}
	if g.state != "active" {
		g.refuse(w, 409, "CONFLICT_IN_USE", "scale requires the settled active state")
		return
	}
	var body struct {
		NodePools []struct {
			NodePool string
			Size     int
		}
		InstancesToDelete []string
	}
	if json.Unmarshal(raw, &body) != nil {
		g.refuse(w, 422, "INVALID_ARGUMENT", "bad body")
		return
	}
	if len(body.InstancesToDelete) > 0 {
		drop := map[string]bool{}
		for _, id := range body.InstancesToDelete {
			drop[id] = true
		}
		for _, p := range g.pools {
			n := 0
			for _, h := range p.hosts {
				if drop[h.id] {
					if h.state != "not_provisioned" {
						g.refuse(w, 409, "INSTANCES_NOT_DEPROVISIONED", "not deprovisioned")
						return
					}
					n++
				}
			}
			if n > 0 {
				p.desired = len(p.hosts) - n
			}
		}
		outcome := g.onScale
		g.onScale = nil
		g.start(func(g *serverGroup) {
			if outcome != nil {
				outcome(g)
				return
			}
			for _, p := range g.pools {
				var kept []serverHost
				for _, h := range p.hosts {
					if !drop[h.id] {
						kept = append(kept, h)
					}
				}
				p.hosts = kept
			}
		})
		g.answer(w, false)
		return
	}
	fix, grow := false, false
	for _, want := range body.NodePools {
		p := g.pools[want.NodePool]
		held := len(p.hosts)
		switch {
		case p.desired != held && want.Size == held:
			fix = true
		case p.desired != held:
			g.refuse(w, 409, "POOL_COUNT_MISMATCH", fmt.Sprintf("desired size of %d but holds %d", p.desired, held))
			return
		case want.Size <= held:
			g.refuse(w, 422, "INVALID_ARGUMENT", "not greater than current")
			return
		default:
			for _, h := range p.hosts {
				if h.state != "running" {
					g.refuse(w, 409, "POOL_HOSTS_NOT_PROVISIONED", "a host in the pool is not provisioned")
					return
				}
			}
			grow = true
		}
	}
	if fix && grow {
		g.refuse(w, 422, "INVALID_ARGUMENT", "mixed")
		return
	}
	for _, want := range body.NodePools {
		g.pools[want.NodePool].desired = want.Size
	}
	if fix {
		// The server writes only the pool row, so the group's updatedAt stays.
		g.answer(w, true)
		return
	}
	outcome := g.onScale
	g.onScale = nil
	g.start(func(g *serverGroup) {
		if outcome != nil {
			outcome(g)
			return
		}
		for id, p := range g.pools {
			g.add(id, p.desired-len(p.hosts), "running")
		}
	})
	g.answer(w, false)
}

func (g *serverGroup) edit(f func()) { g.mu.Lock(); defer g.mu.Unlock(); f() }

// groupRun drives one group with the CLI. Its worker pool starts with one host.
type groupRun struct {
	*cliRun
	*serverGroup
	t *testing.T
}

func newGroupRun(t *testing.T, name string) *groupRun {
	t.Helper()
	return newGroupRunWith(t, name)
}

func newGroupRunWith(t *testing.T, name string, more ...string) *groupRun {
	t.Helper()
	fakeOnly(t, "it answers for the group as the compute service does")
	c := newCLIRun(t)
	g := &serverGroup{t: t, name: name, state: "active", pools: map[string]*serverPool{}, poolUIDs: map[string]string{}}
	g.path = instanceGroupPath(map[string]string{"region": accRegion, "project": accProject, "id": name})
	g.hosts = "/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/instances"
	proxyClusterRequests(t, c, nil, g.serve)
	r := &groupRun{cliRun: c, serverGroup: g, t: t}
	r.size(1, more...)
	r.must("apply", "-auto-approve")
	_, raw := sendFake(t, http.MethodGet, g.path, "")
	var row struct {
		UID       string
		NodePools []struct {
			ID, NodePool string
			DesiredCount int
		}
	}
	if err := json.Unmarshal(raw, &row); err != nil {
		t.Fatal(err)
	}
	g.edit(func() {
		g.gUID = row.UID
		for _, p := range row.NodePools {
			g.pools[p.NodePool] = &serverPool{desired: p.DesiredCount}
			g.poolUIDs[p.NodePool] = p.ID
			g.add(p.NodePool, p.DesiredCount, "running")
		}
		g.on = true
	})
	return r
}

// size writes the configuration: the worker pool's size, and more attributes.
func (r *groupRun) size(size int, more ...string) {
	r.t.Helper()
	r.typed(clusterTypeRef, size, more...)
}

func (r *groupRun) typed(ref string, size int, more ...string) {
	r.t.Helper()
	r.write(formatHCL(fmt.Sprintf("resource %q \"test\" {\n  id = %q\n  cluster_type = %q\n  node_pool = { %q = { size = %d } }\n%s\n}\n",
		instanceGroupType, r.name, ref, accWorkerPool, size, strings.Join(more, "\n"))))
}

func releaseNames(ids ...string) string {
	return fmt.Sprintf("  release_instances = { %q = [\"%s\"] }", accWorkerPool, strings.Join(ids, `", "`))
}

// fails applies the configuration and checks that the command fails with all
// the expected messages.
func (r *groupRun) fails(texts ...string) {
	r.t.Helper()
	out, code := r.runCode("apply", "-auto-approve")
	if code != 1 {
		r.t.Fatalf("the apply exited %d, want 1:\n%s", code, out)
	}
	mustSay(r.t, "failed apply", out, texts...)
}

// ends checks that the pool holds want hosts at that desired size, that the
// next plan has no changes, and that a destroy works.
func (r *groupRun) ends(want int) {
	r.t.Helper()
	r.settles(want)
	r.must("destroy", "-auto-approve")
}

func (r *groupRun) settles(want int) {
	r.t.Helper()
	r.must("plan", "-detailed-exitcode")
	r.edit(func() {
		if pool := r.pools[accWorkerPool]; len(pool.hosts) != want || pool.desired != want || r.state != "active" {
			r.t.Fatalf("the group is %s, asks for %d workers and holds %d, want %d: sent %v", r.state, pool.desired, len(pool.hosts), want, r.writes)
		}
	})
}

func (r *groupRun) moveRow() { r.edit(r.touch) }

func (r *groupRun) apply() { r.t.Helper(); r.must("apply", "-auto-approve") }

func (r *groupRun) next(outcome func(*serverGroup)) {
	r.edit(func() { r.onScale = outcome })
}

// answerOnce refuses the next scale.
func (r *groupRun) answerOnce(code int, reason, message string) {
	r.edit(func() {
		r.preScale = func(g *serverGroup, w http.ResponseWriter) bool {
			g.preScale = nil
			g.refuse(w, code, reason, message)
			return true
		}
	})
}

func fallShort(g *serverGroup) {
	g.reason = "TIMEOUT"
	for id, p := range g.pools {
		g.add(id, max(0, p.desired-len(p.hosts)-1), "running")
	}
}

// Every case grows the workers to 3 and ends there, whatever happened to the
// group in between.
func TestAccInstanceGroup_GrowsAfterTheGroupChanged(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*testing.T, *groupRun){
		"short, then the row moves": func(_ *testing.T, r *groupRun) {
			r.next(fallShort)
			r.fails("The instance group scale failed", "TIMEOUT")
			r.moveRow()
		},
		"short, then renamed outside": func(_ *testing.T, r *groupRun) {
			r.next(fallShort)
			r.fails("TIMEOUT")
			r.edit(func() { r.display = "named in the console" })
		},
		"short, then renamed and corrected outside": func(_ *testing.T, r *groupRun) {
			r.next(fallShort)
			r.fails("TIMEOUT")
			r.edit(func() { r.display, r.pools[accWorkerPool].desired = "named in the console", 2; r.touch() })
			r.must("apply", "-refresh-only", "-auto-approve")
		},
		"short, then the held count is kept": func(_ *testing.T, r *groupRun) {
			r.next(fallShort)
			r.fails("TIMEOUT")
			r.moveRow()
			r.size(2)
			r.apply()
			r.must("plan", "-detailed-exitcode")
			r.size(3)
		},
		"a failed host is removed": func(_ *testing.T, r *groupRun) {
			r.next(func(g *serverGroup) { g.reason = "TIMEOUT"; g.add(accWorkerPool, 1, "degraded") })
			r.fails("TIMEOUT")
			r.fails("POOL_HOSTS_NOT_PROVISIONED")
			r.edit(func() { p := r.pools[accWorkerPool]; p.hosts = p.hosts[:1]; r.touch() })
		},
		"refused with a 403, then the row moves": func(_ *testing.T, r *groupRun) {
			r.answerOnce(http.StatusForbidden, "FORBIDDEN", "not allowed")
			r.fails("not allowed")
			r.moveRow()
		},
		"answered with a 500, then the row moves": func(_ *testing.T, r *groupRun) {
			r.answerOnce(http.StatusInternalServerError, "INTERNAL", "internal error")
			r.fails("internal error")
			r.moveRow()
		},
		"over quota, then the row moves": func(_ *testing.T, r *groupRun) {
			r.answerOnce(http.StatusConflict, "QUOTA_EXCEEDED", "over quota")
			r.fails("QUOTA_EXCEEDED")
			r.moveRow()
		},
		"no capacity, given up, a new description": func(_ *testing.T, r *groupRun) {
			r.next(func(g *serverGroup) { g.reason = "INSUFFICIENT_CAPACITY" })
			r.fails("INSUFFICIENT_CAPACITY")
			r.edit(func() { r.reason = ""; r.touch() }) // a host deprovision clears the reason
			r.size(1)
			r.apply()
			r.size(1, `  description = "later"`)
			r.apply()
			r.size(3)
		},
		"another pool loses a host meanwhile": func(_ *testing.T, r *groupRun) {
			r.next(func(g *serverGroup) {
				g.add(accWorkerPool, 1, "running")
				g.pools["control-plane"].hosts = nil
			})
			r.size(2)
			r.apply()
			r.must("plan", "-detailed-exitcode")
			r.size(3)
		},
		"live counts are missing when it settles": func(_ *testing.T, r *groupRun) {
			r.next(func(g *serverGroup) { g.add(accWorkerPool, 2, "running"); g.omit = 2 })
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newGroupRun(t, "acc-grow-"+groupTestID(name))
			r.size(3)
			change(t, r)
			r.apply()
			r.ends(3)
		})
	}
}

// TestAccInstanceGroup_ShortGrowthNamesTheApplyThatFinishesIt checks the advice
// after refresh records the target size while the pool is growing. If the pool
// falls short, the error directs the user to apply with refresh enabled.
func TestAccInstanceGroup_ShortGrowthNamesTheApplyThatFinishesIt(t *testing.T) {
	t.Parallel()
	r := newGroupRun(t, "acc-short-norefresh")
	r.next(fallShort)
	r.edit(func() { r.hold = true })
	r.size(3, "  timeouts {\n    update = \"2s\"\n  }")
	r.fails("updating")
	r.must("apply", "-refresh-only", "-auto-approve")
	r.edit(func() { r.hold = false })
	r.size(3)
	r.edit(func() { r.finish(); r.writes = nil })
	out, code := r.runCode("apply", "-auto-approve", "-refresh=false")
	if code != 1 || strings.Contains(out, "extra hosts") {
		t.Errorf("the apply without a refresh exited %d:\n%s", code, out)
	}
	mustSay(t, "the apply without a refresh", out, "holds 2 hosts and is configured for 3", "apply` again, without `-refresh=false`")
	r.edit(func() {
		if len(r.writes) != 0 {
			t.Errorf("it sent %v", r.writes)
		}
	})
	r.apply()
	r.ends(3)
}

func groupTestID(name string) string {
	id := strings.NewReplacer(" ", "-", ",", "").Replace(name)
	return strings.Trim(id[:min(len(id), 40)], "-")
}

// TestAccInstanceGroup_ScaleWaitsWhileTheGroupChanges checks that a scale waits
// through a 409 response while another operation updates the group.
func TestAccInstanceGroup_ScaleWaitsWhileTheGroupChanges(t *testing.T) {
	t.Parallel()
	busy := map[string]func(*serverGroup, http.ResponseWriter) bool{
		"quota": func(g *serverGroup, w http.ResponseWriter) bool {
			g.refuse(w, http.StatusConflict, "CONFLICT_IN_USE", "quota accounting is being reconciled; retry shortly")
			g.touch()
			return true
		},
		"operation": func(g *serverGroup, _ http.ResponseWriter) bool {
			g.start(nil) // another caller's operation got in first
			return false
		},
	}
	for name, answer := range busy {
		once := func(g *serverGroup, w http.ResponseWriter) bool {
			g.preScale = nil
			return answer(g, w)
		}
		t.Run("grow/"+name, func(t *testing.T) {
			t.Parallel()
			r := newGroupRun(t, "acc-busy-grow-"+name)
			r.edit(func() { r.preScale = once })
			r.size(3)
			r.apply()
			r.ends(3)
		})
		t.Run("release/"+name, func(t *testing.T) {
			t.Parallel()
			r, _ := newReleasableGroup(t, "acc-busy-release-"+name, nil)
			r.edit(func() { r.preScale = once })
			r.apply()
			r.ends(2)
		})
	}
}

// newReleasableGroup holds three workers, one of them deprovisioned and named
// for release in the configuration.
func newReleasableGroup(t *testing.T, name string, outcome func(*serverGroup)) (*groupRun, string) {
	t.Helper()
	r := newGroupRun(t, name)
	r.size(3)
	r.apply()
	victim := r.deprovisioned()
	r.next(outcome)
	r.size(2, releaseNames(victim))
	return r, victim
}

// TestAccInstanceGroup_ReleaseBesideAnEditInPlace checks that combining a named
// release with an in-place edit doesn't trigger group replacement.
func TestAccInstanceGroup_ReleaseBesideAnEditInPlace(t *testing.T) {
	t.Parallel()
	pinned := clusterTypeRef + "/versions/33333333-3333-3333-3333-333333333333"
	user := func(key, extra string) string {
		return fmt.Sprintf("ssh_access = [{\n username = \"ops\"\n ssh_public_keys = [%q]\n%s\n}]\n allow_replace = true", key, extra)
	}
	plain := user(normalizedKey, "")
	for name, tc := range map[string]struct {
		ssh, ref string
		imported bool
	}{
		"pin":        {plain, pinned, false},
		"import":     {plain, clusterTypeRef, true},
		"empty-sudo": {user(normalizedKey, "sudo = \"\""), clusterTypeRef, false},
		"empty-name": {user(normalizedKey, "display_name = \"\""), clusterTypeRef, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newGroupRunWith(t, "ig-beside-"+name, plain)
			r.size(3, plain)
			r.apply()
			victim := r.deprovisioned()
			uid := liveFakeUID(t, r.path)
			if tc.imported {
				r.must("state", "rm", instanceGroupType+".test")
				r.must("import", instanceGroupType+".test", r.name)
			}
			r.typed(tc.ref, 2, tc.ssh, releaseNames(victim))
			if out := r.must("plan"); strings.Contains(out, "must be replaced") {
				t.Fatalf("the plan replaces the group:\n%s", out)
			}
			r.apply()
			if r.holds(victim) || liveFakeUID(t, r.path) != uid {
				t.Error("the named host wasn't released from the same group")
			}
			r.ends(2)
		})
	}
}

// deprovisioned readies one worker for release and returns its id.
func (r *groupRun) deprovisioned() (victim string) {
	r.edit(func() {
		host := &r.pools[accWorkerPool].hosts[1]
		host.state, victim = "not_provisioned", host.id
		r.touch()
		r.writes = nil
	})
	return victim
}

func (r *groupRun) holds(id string) bool {
	held := false
	r.edit(func() {
		held = slices.ContainsFunc(r.pools[accWorkerPool].hosts, func(h serverHost) bool { return h.id == id })
	})
	return held
}

// The platform admits a release, then fails it. Desired is 2, and the pool
// still holds 3 hosts.
func TestAccInstanceGroup_ReleaseThatFails(t *testing.T) {
	t.Parallel()
	address := accRegion + "/" + accProject + "/"
	for name, next := range map[string]func(*testing.T, *groupRun, string){
		"applied again": func(_ *testing.T, r *groupRun, _ string) {
			r.apply()
			r.ends(2)
		},
		"destroyed with the release configured": func(_ *testing.T, r *groupRun, _ string) {
			r.must("destroy", "-auto-approve")
		},
		"destroyed with the old configuration": func(_ *testing.T, r *groupRun, _ string) {
			r.size(3)
			r.must("plan", "-replace="+instanceGroupAddr)
			r.must("destroy", "-auto-approve")
		},
		"given up": func(_ *testing.T, r *groupRun, victim string) {
			r.size(3, `  description = "x"`)
			r.apply()
			r.size(4)
			r.edit(func() {
				hosts := r.pools[accWorkerPool].hosts
				hosts[slices.IndexFunc(hosts, func(h serverHost) bool { return h.id == victim })].state = "running"
			})
			r.apply()
			r.ends(4)
		},
		"names removed": func(t *testing.T, r *groupRun, _ string) {
			r.size(2)
			mustSay(t, "surplus host", r.must("plan", "-detailed-exitcode"), "holds more hosts than it asks for", "INTERNAL", "set the pool's size to 3")
			r.size(2, `  description = "x"`)
			r.apply()
			r.must("destroy", "-auto-approve")
		},
		"state removed and imported": func(t *testing.T, r *groupRun, victim string) {
			r.must("state", "rm", instanceGroupAddr)
			r.must("import", instanceGroupAddr, address+r.name)
			mustSay(t, "plan after import", r.must("plan"), "Instance group will release named hosts", victim)
			r.apply()
			r.ends(2)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, victim := newReleasableGroup(t, "acc-release-fails-"+groupTestID(name), func(g *serverGroup) { g.reason = "INTERNAL" })
			r.fails("INTERNAL", victim)
			if !r.holds(victim) {
				t.Fatal("the fixture must keep the host")
			}
			next(t, r, victim)
			if name != "given up" && name != "names removed" && r.holds(victim) && r.on {
				t.Errorf("host %s is still held", victim)
			}
		})
	}
}

// The release works, and something else changes before the provider confirms it.
func TestAccInstanceGroup_ReleaseWhileTheGroupChanges(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*serverGroup){
		"nothing": func(*serverGroup) {},
		"another pool replaces a host": func(g *serverGroup) {
			g.pools["control-plane"].hosts = nil
			g.add("control-plane", 1, "running")
		},
		"the row moves again": func(g *serverGroup) { g.touchAfter = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var victim string
			r, named := newReleasableGroup(t, "acc-release-"+groupTestID(name), func(g *serverGroup) {
				p := g.pools[accWorkerPool]
				p.hosts = slices.DeleteFunc(p.hosts, func(h serverHost) bool { return h.id == victim })
				change(g)
			})
			victim = named
			r.apply()
			r.settles(2)
			r.apply()
			r.size(2)
			r.apply()
			r.edit(func() {
				if len(r.writes) != 1 {
					t.Errorf("sent %v, want one release", r.writes)
				}
			})
			r.ends(2)
		})
	}
}

// A pool the configuration starts naming holds 1 host and asks for 2.
func TestAccInstanceGroup_NamesAPoolThatFellShort(t *testing.T) {
	t.Parallel()
	for size, writes := range map[int]int{1: 1, 2: 2} {
		t.Run(fmt.Sprintf("size %d", size), func(t *testing.T) {
			t.Parallel()
			r := newGroupRun(t, fmt.Sprintf("acc-name-short-%d", size))
			pools := func(more string) {
				r.write(formatHCL(fmt.Sprintf("resource %q \"test\" {\n  id = %q\n  cluster_type = %q\n  node_pool = { control-plane = { size = 1 }%s }\n}\n",
					instanceGroupType, r.name, clusterTypeRef, more)))
			}
			pools("")
			r.apply()
			r.edit(func() { r.pools[accWorkerPool].desired = 2; r.touch() })
			pools(fmt.Sprintf(", %s = { size = %d }", accWorkerPool, size))
			r.apply()
			r.must("plan", "-detailed-exitcode")
			r.edit(func() {
				if held := len(r.pools[accWorkerPool].hosts); held != size || len(r.writes) != writes {
					t.Errorf("the pool holds %d hosts after %v, want %d", held, r.writes, size)
				}
			})
			r.must("destroy", "-auto-approve")
		})
	}
}

// TestAccInstanceGroup_ReleasesNothingThePlanKept checks that apply doesn't
// release a host the approved plan kept, even if another caller grows the pool
// after planning.
func TestAccInstanceGroup_ReleasesNothingThePlanKept(t *testing.T) {
	t.Parallel()
	r, named := newReleasableGroup(t, "acc-plan-kept", nil)
	r.size(3, releaseNames(named), `  description = "x"`)
	mustSay(t, "plan", r.must("plan", "-out=kept.tfplan"), "Named instances stay in the instance group", named)
	r.edit(func() { r.add(accWorkerPool, 1, "running"); r.pools[accWorkerPool].desired = 4; r.touch() })
	out, code := r.runCode("apply", "kept.tfplan")
	if code != 1 || len(r.writes) != 0 || !r.holds(named) {
		t.Fatalf("exit %d, sent %v, still holds the host %t:\n%s", code, r.writes, r.holds(named), out)
	}
	mustSay(t, "apply", out, "Plan again")
	r.must("destroy", "-auto-approve")
}

// A pool holds a host above its desired size. Metadata still applies, and the
// messages say how to go on.
func TestAccInstanceGroup_UpdatesBesideASurplusHost(t *testing.T) {
	t.Parallel()
	description := func(r *groupRun) string {
		_, raw := sendFake(t, http.MethodGet, r.path, "")
		var row struct{ Description string }
		if err := json.Unmarshal(raw, &row); err != nil {
			t.Fatal(err)
		}
		return row.Description
	}
	t.Run("nobody named it", func(t *testing.T) {
		t.Parallel()
		r := newGroupRun(t, "acc-surplus")
		r.edit(func() { r.add(accWorkerPool, 1, "deleting"); r.touch() })
		mustSay(t, "plan", r.must("plan", "-detailed-exitcode"), "holds more hosts than it asks for", "set the pool's size to 2")
		r.size(1, `  description = "x"`)
		r.apply()
		if got := description(r); got != "x" {
			t.Errorf("description = %q, want x", got)
		}
		r.size(2)
		r.apply()
		r.ends(2)
	})
	t.Run("its release failed", func(t *testing.T) {
		t.Parallel()
		var named string
		r, id := newReleasableGroup(t, "acc-surplus-named", func(g *serverGroup) {
			g.reason = "INTERNAL"
			hosts := g.pools[accWorkerPool].hosts
			hosts[slices.IndexFunc(hosts, func(h serverHost) bool { return h.id == named })].state = "degraded"
		})
		named = id
		r.fails("INTERNAL", named)
		r.size(2, releaseNames(named), `  description = "x"`)
		r.fails("degraded", "remove its name and set the pool's size")
		if got := description(r); got != "x" {
			t.Errorf("description = %q, want x", got)
		}
		r.size(3, `  description = "x"`)
		r.apply()
		r.ends(3)
	})
}

// TestAccInstanceGroup_NamesMoreHostsThanThePoolLoses names two hosts for
// release after another caller has reduced the pool to three hosts. Only one
// more host needs to leave. Planning warns, apply fails without writing, and
// destroy can proceed.
func TestAccInstanceGroup_NamesMoreHostsThanThePoolLoses(t *testing.T) {
	t.Parallel()
	r := newGroupRun(t, "acc-names-too-many")
	r.size(4)
	r.apply()
	var named []string
	r.edit(func() {
		p := r.pools[accWorkerPool]
		for i := range 2 {
			p.hosts[i].state = "not_provisioned"
			named = append(named, p.hosts[i].id)
		}
		p.hosts, p.desired, r.writes = p.hosts[:3], 3, nil
		r.touch()
	})
	r.size(2, releaseNames(named...))
	mustSay(t, "plan", r.must("plan"), "don't match the pool's size")
	r.fails("names 2 of them")
	if len(r.writes) != 0 {
		t.Errorf("sent %v", r.writes)
	}
	r.must("destroy", "-auto-approve")
}

// A gateway answers 503 for a release that the platform took and finished.
func TestAccInstanceGroup_ReleaseFinishedBehindA503(t *testing.T) {
	t.Parallel()
	r, _ := newReleasableGroup(t, "acc-release-503", nil)
	r.edit(func() {
		r.preScale = func(g *serverGroup, w http.ResponseWriter) bool {
			g.preScale = nil
			g.scale(httptest.NewRecorder(), []byte(g.writes[len(g.writes)-1]))
			g.refuse(w, http.StatusServiceUnavailable, "UNAVAILABLE", "upstream connect error")
			return true
		}
	})
	r.apply()
	if len(r.writes) != 1 {
		t.Errorf("sent %v, want one release", r.writes)
	}
	r.ends(2)
}

func TestAccInstanceGroup_WaitsForAHostThatIsLeaving(t *testing.T) {
	t.Parallel()
	r, named := newReleasableGroup(t, "acc-host-leaving", nil)
	r.edit(func() {
		hosts := r.pools[accWorkerPool].hosts
		hosts[slices.IndexFunc(hosts, func(h serverHost) bool { return h.id == named })].state = "deleting"
	})
	out, code := r.runCode("apply", "-auto-approve")
	if code != 1 || strings.Contains(out, "Deprovision it") || len(r.writes) != 0 {
		t.Fatalf("exit %d, sent %v:\n%s", code, r.writes, out)
	}
	mustSay(t, "apply", out, "Wait until it's gone")
	r.must("destroy", "-auto-approve")
}

// TestAccInstanceGroup_GrowsADrainedPoolAgain tests growth after the first
// attempt finds no hosts. The empty pool's reservation stays released. The
// platform accepts another growth request but rejects a correction to zero.
func TestAccInstanceGroup_GrowsADrainedPoolAgain(t *testing.T) {
	t.Parallel()
	r := newGroupRun(t, "acc-regrow")
	r.edit(func() { p := r.pools[accWorkerPool]; p.hosts, p.desired = nil, 0; r.touch() })
	r.size(0)
	r.apply()
	regrow := func(outcome func(*serverGroup)) func(*serverGroup, http.ResponseWriter) bool {
		return func(g *serverGroup, w http.ResponseWriter) bool {
			if strings.Contains(g.writes[len(g.writes)-1], `"size":0`) {
				g.refuse(w, http.StatusConflict, "RESERVATION_RELEASED", "its counts reset to 0. Scale the pool up to reserve hosts for it again.")
				return true
			}
			g.preScale, g.pools[accWorkerPool].desired = nil, 2
			g.start(outcome)
			g.answer(w, false)
			return true
		}
	}
	r.edit(func() { r.preScale = regrow(func(g *serverGroup) { g.reason = "INSUFFICIENT_CAPACITY" }) })
	r.size(2)
	r.fails("INSUFFICIENT_CAPACITY")
	r.edit(func() { r.preScale = regrow(func(g *serverGroup) { g.add(accWorkerPool, 2, "running") }) })
	r.apply()
	r.ends(2)
}

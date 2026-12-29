//go:build unix

package acceptance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// TestAccPipeline_NewReleaseCluster shares one cluster created by this build
// across checks. Tests in testmatrix.RequestedTests each use a separate
// cluster. Checks report results independently and continue after a failure.
func TestAccPipeline_NewReleaseCluster(t *testing.T) { //nolint:paralleltest // real cases take turns holding capacity
	if !realAPI {
		t.Parallel()
	}
	runNewCluster(t, nil)
}

// newCluster is the shared cluster with the states and servers the other checks
// need.
type newCluster struct {
	*sharedCluster
	turn         *hardwareturn.Turn
	api          string
	pools        map[string]map[string]int
	start, grown int
	recovered    *pipelineRun // the state the cluster gets destroyed from, nil if its recovery failed
	short        *pipelineRun // the short cluster the current check made
	ran          []string
	// broken fails a check on purpose, after it ran.
	broken map[string]func(*newCluster)
}

func runNewCluster(t *testing.T, broken map[string]func(*newCluster)) {
	t.Helper()
	p := newPipelineRun(t, "one")
	defer p.verifyBackend()
	n := &newCluster{turn: hardwareturn.FromEnv(), broken: broken,
		api:           realOr(provider.EnvVar("API_VERSION"), "v1.3.2-rc.2"),
		sharedCluster: &sharedCluster{pipelineRun: p, held: p, old: p.token, display: p.name}}
	p.addEnv(provider.EnvVar("API_VERSION"), n.api)
	n.configure()
	n.uid = p.create()
	n.tags = p.observe().Tags
	n.onOneServer(t)
	n.recoverApart(t)
	n.onTwoServers(t)
	left := ""
	if !n.destroyIt(t) {
		left = "the shared cluster " + describeCluster(n.path, n.uid)
	}
	// The checks share one server. Each cluster must be gone before the next check
	// starts.
	short := func(name string, run func(*testing.T)) {
		n.short = nil
		n.sub(t, name, func(t *testing.T) {
			if left != "" {
				t.Fatalf("blocked, %s wasn't confirmed gone, so its server may still be in use", left)
			}
			run(t)
		})
		if n.short != nil && !n.short.confirmedGone {
			left = "the short cluster " + n.short.describeOwned()
		}
	}
	short(testmatrix.NewClusterOwnDestroy, n.destroyCreating)
	short(testmatrix.NewClusterLostCreate, n.loseTheCreate)
	for _, cli := range otherCLIs(t) {
		_, name := testmatrix.NewClusterCLIChecks(testmatrix.CLILabel(cli))
		short(name, func(t *testing.T) { n.createAndDestroyOn(t, cli) })
	}
	if want := newClusterCheckNames(t); !slices.Equal(n.ran, want) {
		t.Errorf("ran %v, want every named check in this order: %v", n.ran, want)
	}
}

func newClusterCheckNames(t *testing.T) []string {
	t.Helper()
	var labels, names []string
	for _, cli := range otherCLIs(t) {
		labels = append(labels, testmatrix.CLILabel(cli))
	}
	for _, name := range testmatrix.NewClusterChecks(labels) {
		names = append(names, strings.TrimPrefix(name, testmatrix.PipelineNewClusterTest+"/"))
	}
	return names
}

// configure sets what the create asks for: an absolute cluster type, and an
// empty worker pool where the API can grow one.
func (n *newCluster) configure() {
	p := n.pipelineRun
	n.grown = 1
	if provider.EmptyPoolScaleAffected(n.api) {
		n.start, n.grown = 1, 2
	}
	if realAPI {
		var companions []string
		if base := realOr("ACC_REAL_PIPELINE_SCALE_BASE_POOL", ""); base != "" {
			companions = append(companions, base)
		}
		n.pools = p.configureScalePools(p.pinClusterTypeVersion(clusterTypeRef), n.start, n.grown, companions...)
	} else {
		n.pools = map[string]map[string]int{accControlPlanePool: {"node_count": 1}, accWorkerPool: {"node_count": n.start}}
		p.setInterruptedWritePools(n.pools)
	}
	p.addEnv("TF_VAR_cluster_type", p.recorder.endpoint+clusterTypeRef)
}

// sub runs a check without the shared state setup.
func (n *newCluster) sub(t *testing.T, name string, run func(*testing.T)) bool {
	t.Helper()
	n.ran = append(n.ran, name)
	passed := t.Run(name, func(t *testing.T) {
		n.report(t)
		run(t)
		if fail := n.broken[name]; fail != nil {
			fail(n)
		}
	})
	n.report(t)
	return passed
}

// report sends every state's failures to the check that runs now.
func (n *newCluster) report(t *testing.T) {
	n.reportTo(t)
}

// on runs a check of the shared cluster on this one.
func (n *newCluster) on(t *testing.T, check sharedCheck) bool {
	t.Helper()
	n.ran = append(n.ran, check.name)
	run := check.run
	check.run = func(s *sharedCluster) {
		n.report(s.t)
		run(s)
		if fail := n.broken[check.name]; fail != nil {
			fail(n)
		}
	}
	passed := n.check(t, check)
	n.report(t)
	return passed
}

func (n *newCluster) state(name string, run func()) sharedCheck {
	return sharedCheck{name, true, func(*sharedCluster) { run() }}
}

func (n *newCluster) shared(t *testing.T, names ...string) {
	t.Helper()
	all := sharedChecks()
	for _, name := range names {
		n.on(t, all[slices.IndexFunc(all, func(c sharedCheck) bool { return c.name == name })])
	}
}

// platformRow is what the platform holds, or nil if it doesn't say.
func (n *newCluster) platformRow() *pipelineCluster {
	n.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), harnessCallLimit)
	defer cancel()
	row, err := n.readUntilDeadline(ctx)
	if err != nil {
		n.t.Logf("checking whether the shared cluster can release a server: %v", err)
		return nil
	}
	return row
}

// firstToken changes the token in the first apply after the create. Later
// applies rewrite what the provider keeps beside the state.
func (n *newCluster) firstToken() {
	p := n.held
	p.useToken(pipelineRandomHex(p.t, 32))
	_, plan := p.plan("first-token", 0)
	p.requireActions("the first token change", plan, "update")
	start := p.recorder.mark()
	p.apply("first-token")
	p.requireWrites(start, "the first token change", pipelineRequest{method: http.MethodPatch, path: p.path, status: http.StatusOK})
	row := p.observe()
	if row.UID != n.uid || row.Tags[createTokenKey] != p.token {
		p.t.Fatalf("the first token change left UID %s with the new token = %t, want %s", row.UID, row.Tags[createTokenKey] == p.token, n.uid)
	}
	p.requireEmptyPlan("first-token-settled")
	n.old, n.tags = p.token, row.Tags
}

func (n *newCluster) onOneServer(t *testing.T) {
	t.Helper()
	n.on(t, sharedCheck{testmatrix.NewClusterFirstToken, false, func(*sharedCluster) { n.firstToken() }})
	n.shared(t, testmatrix.SharedAbsoluteType, testmatrix.SharedMove, testmatrix.SharedOlderCluster, testmatrix.SharedTags,
		testmatrix.SharedRename, testmatrix.SharedRefusedVersion, testmatrix.SharedScopeID, testmatrix.SharedScopeProject,
		testmatrix.SharedScopeRegion, testmatrix.SharedWrongToken, testmatrix.SharedMissingToken)
	for _, cli := range otherCLIs(t) {
		name, _ := testmatrix.NewClusterCLIChecks(testmatrix.CLILabel(cli))
		n.on(t, sharedCheck{name, false, func(*sharedCluster) { n.existingOn(cli) }})
	}
}

// recoverApart tests recovery on a copy of the original state. Recovery removes
// the row that the scale test needs, so the scale test uses the original. Run
// recovery first because scaling can take hours or fail to finish.
func (n *newCluster) recoverApart(t *testing.T) {
	t.Helper()
	apart := n.newDirectory()
	apart.backend = newPipelineStateBackend(t)
	// Without a state that holds the cluster, the check adopts it first.
	recovery := sharedCheck{testmatrix.SharedRecovery, n.held == nil, func(s *sharedCluster) {
		kept := s.held
		defer func() { s.held = kept }()
		apart.takeOver(kept)
		s.held = apart
		s.recoverWithNewToken()
	}}
	if n.on(t, recovery) {
		n.recovered = apart
	}
}

// takeOver makes the run go on from a copy of another one's configuration and
// state. It keeps its own directory and backend.
func (p *pipelineRun) takeOver(from *pipelineRun) {
	cli, backend := p.cliRun, p.backend
	*p = *from
	p.cliRun, p.backend = cli, backend
	p.t, p.env, p.terraform = from.t, slices.Clone(from.env), from.terraform
	path := "/" + p.name
	p.backend.attach(p.cliRun, path)
	p.backend.states[path] = []byte(from.savedBackendState())
	from.copyConfig(p)
	p.init()
}

// onTwoServers reserves the extra server for scaling. The duplicate ID test
// runs while that quota is still free so an unintended create can reach the
// API's ID check. If the server is unavailable, only these checks fail and
// cleanup still destroys the cluster.
func (n *newCluster) onTwoServers(t *testing.T) {
	t.Helper()
	if err := n.turn.Grow(t.Context()); err != nil {
		for _, name := range []string{testmatrix.SharedTakenID, testmatrix.NewClusterKilledScale, testmatrix.NewClusterEmptyPool} {
			n.on(t, sharedCheck{name, false, func(s *sharedCluster) { s.t.Fatalf("it needs one more server: %v", err) }})
		}
		return
	}
	n.shared(t, testmatrix.SharedTakenID)
	scaled := n.on(t, n.state(testmatrix.NewClusterKilledScale, func() {
		p := n.held
		// The scale runs on the pinned version the cluster is bound to.
		n.pinBoundVersion()
		display := n.display + "-again"
		n.pools = interruptedWriteWorkers(n.pools, n.start)
		p.finishKilledRename(n.uid, n.display, display, n.pools, n.start, n.grown)
		n.display = display
		p.addEnv("TF_VAR_display_name", display)
		p.requireSettledPools("recovery", n.uid, n.pools)
		n.requireUnchanged("the killed scale")
	}))
	n.on(t, sharedCheck{testmatrix.NewClusterEmptyPool, scaled, func(*sharedCluster) {
		if !scaled {
			n.t.Fatalf("depends on %s, which failed", testmatrix.NewClusterKilledScale)
		}
		p := n.held
		if noReservations() {
			p.t.Log(noReservationsScaleDown)
			return
		}
		p.emptyPool(n.uid, n.pools)
		n.pools = interruptedWriteWorkers(n.pools, 0)
		if provider.EmptyPoolScaleAffected(n.api) {
			p.refuseToGrowEmptyPool(n.uid, n.pools)
		}
		p.addEnv("TF_VAR_cluster_type", clusterTypeRef)
		n.adoptOnlyOff()
	}})
	if row := n.platformRow(); row != nil && row.nodesIn(accWorkerPool) == 0 {
		if err := n.turn.Shrink(); err != nil {
			t.Error(err)
		}
	}
}

func (n *newCluster) pinBoundVersion() {
	p := n.held
	bound := n.observe().ClusterType
	at := strings.Index(bound, "/versions/")
	if at < 0 {
		p.t.Fatalf("the cluster is bound to %q, which names no version", bound)
	}
	start := p.recorder.mark()
	p.addEnv("TF_VAR_cluster_type", clusterTypeRef+bound[at:])
	n.adoptOnlyOff()
	p.requireNoWrites(start, "pinning the version the cluster is bound to")
}

// destroyIt destroys the cluster from the recovered state while the platform's
// first two answers get lost. It returns whether the cluster is gone.
func (n *newCluster) destroyIt(t *testing.T) bool {
	t.Helper()
	// Wait before repairing tags or adopting into an empty state.
	n.sub(t, testmatrix.NewClusterDestroy, func(t *testing.T) {
		limit := 20 * time.Second
		if realAPI {
			limit = time.Until(pipelineDeadline(t)).Round(time.Second)
		}
		row, err := awaitActiveCluster(t.Context(), n.readUntilDeadline, n.uid, limit, n.deletePollInterval())
		if err != nil {
			t.Fatal(err)
		}
		left := interruptedWriteWorkers(maps.Clone(n.pools), max(0, row.nodesIn(accWorkerPool)))
		n.held = n.recovered
		for _, p := range []*pipelineRun{n.pipelineRun, n.held} {
			if p != nil {
				p.t = t
				p.setInterruptedWritePools(left)
				p.addEnv("TF_VAR_display_name", n.display)
			}
		}
		n.ready()
		if n.held == nil {
			n.held = n.emptyState()
			n.adoptAgain()
		}
		p := n.held
		n.adoptOnlyOff()
		if n.earlier != "" {
			p.addEnv("TF_VAR_cluster_type", n.earlier)
		}
		_, plan := p.adopt()
		p.requireActions("adopt", plan, "update")
		p.checkDisplay(n.uid, n.display)
		p.destroyAfterLostAnswers(n.uid, unansweredDelete, unansweredDropped)
		p.requireCreates(1 + n.refused)
	})
	return n.cleanup()
}

// destroyAfterLostAnswers loses the first answers and returns the first apply's
// exit code. If the platform still refuses the delete, another apply finishes it.
func (p *pipelineRun) destroyAfterLostAnswers(uid string, lost ...unansweredWrite) int {
	p.t.Helper()
	var answers []int
	var want []pipelineRequest
	for _, write := range lost {
		answers = append(answers, write.answer)
		want = append(want, pipelineRequest{method: http.MethodDelete, path: p.path, status: write.answer, fixture: true})
	}
	if rows := p.state(); len(rows) != 1 {
		p.t.Fatalf("the state holds %d managed instances before the destroy, want 1", len(rows))
	}
	p.planDestroy("destroy", uid)
	start := p.recorder.mark()
	disarm := p.recorder.interceptWrite(p.t, http.MethodDelete, p.path, answers...)
	out, code := p.expectAny([]int{0, 1}, "apply", "-input=false", "destroy.tfplan")
	disarm()
	p.requireNoManualRecovery("apply destroy", out)

	sent := p.recorder.writesSince(start)
	p.t.Logf("unanswered write sequence: %v", sent)
	if err := checkDestroyAfterLostAnswers(p.path, sent, want, code); err != nil {
		p.t.Fatalf("%v\n%s", err, out)
	}
	if code == 0 {
		p.confirmDestroyed(uid, start)
		p.requireNoManagedState()
	} else {
		p.checkHeldUID(uid)
		p.destroyOnceMore(uid, start)
	}
	return code
}

// checkDestroyAfterLostAnswers verifies the first apply's sequence of deletes.
// After the lost responses, only 429 or 503 can precede another retry. The last
// response determines the expected exit code.
func checkDestroyAfterLostAnswers(path string, sent, lost []pipelineRequest, code int) error {
	if len(sent) <= len(lost) || !slices.Equal(sent[:len(lost)], lost) {
		return fmt.Errorf("unanswered write sequence: got %v, want the lost deletes %v followed by platform deletes", sent, lost)
	}
	for i, row := range sent[len(lost):] {
		if row != (pipelineRequest{method: http.MethodDelete, path: path, status: row.status}) {
			return fmt.Errorf("unanswered write sequence: got %v, want a platform delete of %s", row, path)
		}
		if i+len(lost) < len(sent)-1 {
			if row.status != http.StatusTooManyRequests && row.status != http.StatusServiceUnavailable {
				return fmt.Errorf("unanswered write sequence: got %v, want 429 or 503 before the final delete", row)
			}
			continue
		}
		switch row.status {
		case http.StatusNoContent:
			if code != 0 {
				return errors.New("the destroy failed, although the platform accepted its delete")
			}
		case http.StatusConflict, http.StatusGatewayTimeout, http.StatusServiceUnavailable:
		default:
			return fmt.Errorf("unanswered write sequence: got %v, want 204, 409, 504 or 503 for the final delete", row)
		}
	}
	return nil
}

// refusalWait limits how long the test tolerates repeated delete refusals. It's
// separate from the provider timeout because the platform controls when it
// accepts a delete.
func refusalWait(t *testing.T) time.Duration {
	t.Helper()
	if !realAPIRequested() {
		return 20 * time.Second
	}
	return waitSetting(t, "ACC_REAL_PIPELINE_REFUSAL_WAIT", 2*time.Hour)
}

// destroyOnceMore retries a normal destroy after a refusal at recorder row
// refused or later. Deletion may already be complete or in progress. The
// platform has a limited time to accept the delete if it refuses again.
func (p *pipelineRun) destroyOnceMore(uid string, refused int) {
	p.t.Helper()
	const label = "destroy-again"
	limit := refusalWait(p.t)
	deadline := time.Now().Add(limit)
	ctx, cancel := context.WithDeadline(p.t.Context(), deadline)
	defer cancel()
	for {
		pause := p.refusedFor(refused)
		if left := max(0, time.Until(deadline)).Round(time.Second); pause > left {
			p.t.Fatalf("the platform refused the delete, and the next destroy of %s needs to wait %s, with %s left", describeCluster(p.path, uid), pause, left)
		}
		p.t.Logf("the platform refused the delete of %s, so another destroy follows in %s", describeCluster(p.path, uid), pause)
		if err := waitCleanupPoll(ctx, pause); err != nil {
			p.t.Fatalf("the platform still refused to delete %s after %s", describeCluster(p.path, uid), limit)
		}
		var planned int
		var plan *tfjson.Plan
		// Any new plan is judged as the first one is. It can also find the cluster gone.
		again := func() {
			planned = p.recorder.mark()
			plan = p.saveDestroyPlan(label)
			refused = p.recorder.mark()
		}
		again()
		out, code := p.expectAgain(again, []int{0, 1}, "apply", "-input=false", label+".tfplan")
		p.requireNoManualRecovery("apply "+label, out)
		if code == 0 {
			if err := checkDestroyRetry(plan, p.address(), uid, p.path, p.recorder.traceSince(p.path, planned), refused-planned); err != nil {
				p.t.Fatal(err)
			}
			p.confirmDestroyed(uid, planned)
			p.requireNoManagedState()
			return
		}
		p.checkHeldUID(uid)
		if trace := p.recorder.traceSince(p.path, refused); !trace.refusedLast() {
			p.t.Fatalf("the second destroy failed, although the platform didn't refuse its delete: %v\n%s", trace.rows, out)
		}
	}
}

// refusedFor is how long the platform asked to wait in its last answer since
// start, or a short pause if it named no time.
func (p *pipelineRun) refusedFor(start int) time.Duration {
	answers := p.recorder.answersBetween(p.path, start, p.recorder.mark())
	for _, answer := range slices.Backward(answers) {
		if answer.retryAfter > 0 {
			return answer.retryAfter
		}
	}
	return pipelineOutagePause()
}

// refusedLast is whether the platform answered the last write with a refusal or
// left it open.
func (d destroyTrace) refusedLast() bool {
	for _, row := range slices.Backward(d.rows) {
		if pipelineClusterPath(row.path) && pipelineWrite(row.method, row.path) {
			return row.status == http.StatusConflict || row.status == http.StatusTooManyRequests || row.status >= 500
		}
	}
	return false
}

// checkDestroyRetry judges a second destroy that ended well by its own requests.
// applied is the row its apply starts at.
func checkDestroyRetry(plan *tfjson.Plan, address, uid, path string, trace destroyTrace, applied int) error {
	from := applied
	if len(pipelineManagedChanges(plan)) == 0 {
		// The plan's refresh saw the cluster gone, and the apply had nothing to do.
		from = 0
	} else if err := checkDestroyPlan("destroy-again", plan, address, uid); err != nil {
		return err
	}
	accepted, last := 0, applied-1
	for i, row := range trace.rows {
		if !pipelineClusterPath(row.path) || !pipelineWrite(row.method, row.path) {
			continue
		}
		if row.method != http.MethodDelete || row.path != path || i < applied {
			return fmt.Errorf("the second destroy sent %v, want only deletes of %s from its apply", row, path)
		}
		if row.status >= 200 && row.status < 300 {
			accepted++
		}
		last = i
	}
	if accepted > 1 {
		return fmt.Errorf("the second destroy sent %d accepted deletes, want at most one: %v", accepted, trace.rows)
	}
	seen := slices.DeleteFunc(slices.Clone(trace.answers), func(answer clusterAnswer) bool { return answer.row < from })
	trace.answers = seen
	if err := trace.provesGone(path, uid); err != nil {
		return fmt.Errorf("the second destroy returned success before it saw the cluster gone: %w", err)
	}
	if accepted == 1 {
		return nil
	}
	return trace.checkLiveReadsAfter(last, uid)
}

// checkLiveReadsAfter rejects two reads of the same live UID without an
// accepted delete. A read showing absence, a different UID, or deletion resets
// the count.
func (d destroyTrace) checkLiveReadsAfter(last int, uid string) error {
	live := 0
	for _, answer := range d.answers {
		if answer.row <= last {
			continue
		}
		switch {
		case answer.gone || answer.uid != "" && (answer.uid != uid || answer.state == "deleting" || answer.state == "deleted"):
			live = 0
		case answer.uid == uid:
			live++
			if live == 2 {
				return fmt.Errorf("the second destroy saw UID %s %s and has no accepted delete: %v", uid, answer.state, d.rows)
			}
		}
	}
	return nil
}

// destroyCreating destroys a cluster while it's creating, from the state whose
// create timed out. The create has no tags of its own and a pinned version.
func (n *newCluster) destroyCreating(t *testing.T) {
	p := newPipelineRun(t, "own")
	n.short = p
	defer p.verifyBackend()
	p.stopWhileCreating()
	p.askForNoWorker()
	writeFile(t, filepath.Join(p.dir, "tags_override.tf"), fmt.Sprintf("resource %q %q { tags = {} }\n", clusterType, "test"))
	p.adoptAndDestroyCreating(p.createStillCreating())
}

// loseTheCreate kills the runner that sent the create, then adopts the cluster
// into an empty state while it's still creating, and destroys it from there.
func (n *newCluster) loseTheCreate(t *testing.T) {
	p := newPipelineRun(t, "lost")
	n.short = p
	defer p.verifyBackend()
	p.stopWhileCreating()
	p.askForNoWorker()
	_, plan := p.plan("killed", 0)
	p.requireActions("create", plan, "create")
	heldUID := p.applyKilled("killed", http.MethodPost, clusterCollection)
	uid := p.requireHeldCreate(heldUID)
	p.requireNoManagedState()
	p.reclaimBackendLock()

	fresh := p.freshWorkingDirectory()
	fresh.addEnv("TF_VAR_adopt_only", "true")
	fresh.adoptStateIntoEmptyState(uid, "creating")
	// The test infers from the current creating status that the cluster was still
	// being created during adoption.
	if got := fresh.observe(); got.UID != uid || got.State != "creating" {
		t.Fatalf("the cluster is %s %s after the adoption, want %s creating, or this shows nothing", got.UID, got.State, uid)
	}
	start := fresh.recorder.mark()
	fresh.destroy(uid)
	// The platform may require cancellation before deletion, so assert only the
	// final state.
	sent := fresh.recorder.writesSince(start)
	t.Logf("destroy write sequence: %v", sent)
	if accepted := (pipelineRequest{method: http.MethodDelete, path: p.path, status: http.StatusNoContent}); len(sent) == 0 || sent[len(sent)-1] != accepted {
		t.Fatalf("the destroy sent %v, want an accepted delete last", sent)
	}
	fresh.requireCreates(1)
}

// askForNoWorker configures the smallest cluster, on a pinned version.
func (p *pipelineRun) askForNoWorker() {
	p.t.Helper()
	if realAPI {
		p.pinPipelineWorkerCounts(0, 0)
		return
	}
	p.pinClusterTypeVersion(clusterTypeRef)
	p.setInterruptedWritePools(map[string]map[string]int{accControlPlanePool: {"node_count": 1}, accWorkerPool: {"node_count": 0}})
}

func (p *pipelineRun) stopWhileCreating() {
	if !realAPI {
		p.addEnv("TF_VAR_display_name", neverSettles)
	}
	p.addEnv("TF_VAR_create_timeout", realOr("ACC_REAL_PIPELINE_SHORT_TIMEOUT", "1s"))
}

func (p *pipelineRun) createStillCreating() string {
	p.t.Helper()
	_, plan := p.plan("timeout", 0)
	p.requireActions("create", plan, "create")
	pipelineRequireWaitFailure(p.t, "timed-out create", p.applyExpect("timeout", 1))
	row := p.observe()
	p.ownCreated(row.UID)
	if row.State != "creating" || row.Tags[createTokenKey] != p.token {
		p.t.Fatalf("the timed-out create left the cluster %s, with its token = %t", row.State, row.Tags[createTokenKey] == p.token)
	}
	if !strings.HasSuffix(row.ClusterType, p.pinnedVersion) {
		p.t.Fatalf("the platform bound cluster type %q, want the pinned version %q", row.ClusterType, p.pinnedVersion)
	}
	p.checkState(row.UID, "creating")
	p.requireCreates(1)
	return row.UID
}

func (p *pipelineRun) adoptAndDestroyCreating(uid string) {
	p.t.Helper()
	start := p.recorder.mark()
	p.adopt()
	p.checkState(uid, "creating")
	if got := p.observe().State; got != "creating" {
		p.t.Fatalf("cluster state = %q before the destroy plan, want creating", got)
	}
	for _, request := range p.recorder.snapshot()[start:] {
		if request.path == p.path+"/runtime/events" {
			p.t.Fatalf("adoption polled the create operation: %+v", request)
		}
	}
	p.destroy(uid)
	p.requireCreates(1)
}

// The other CLIs' mirrors, by the registry each engine reads.
var pipelineEngineMirrors = map[string]*pipelineProviderMirror{
	"terraform": {name: "pipeline-terraform-mirror", host: "registry.terraform.io", build: buildProviderBinary},
	"tofu":      {name: "pipeline-tofu-mirror", host: openTofuRegistry, build: buildProviderBinary},
}

func otherCLIs(t *testing.T) []string {
	t.Helper()
	clis := strings.Fields(os.Getenv(testmatrix.OtherCLIsEnv))
	for _, cli := range clis {
		if pipelineEngineMirrors[filepath.Base(cli)] == nil || !filepath.IsAbs(cli) {
			t.Fatalf("%s names %q, want the absolute path of a terraform or tofu", testmatrix.OtherCLIsEnv, cli)
		}
	}
	return clis
}

// useCLI makes the run's commands go to another CLI, before its init.
func (p *pipelineRun) useCLI(cli string) {
	p.t.Helper()
	p.mirror = pipelineEngineMirrors[filepath.Base(cli)]
	p.engine, p.terraform = p.mirror.host, cli
	writeFile(p.t, p.rc, p.mirror.rc(p.t))
	out := p.expect(0, "version", "-json")
	var said struct {
		Version string `json:"terraform_version"`
	}
	_, version, _ := strings.Cut(testmatrix.CLILabel(cli), "_")
	if err := json.Unmarshal([]byte(out), &said); err != nil || said.Version != version {
		p.t.Fatalf("%s is version %q, want %q: %v", cli, said.Version, version, err)
	}
}

// existingOn uses another CLI to adopt the cluster into empty state, verify a
// clean plan, add and remove a tag, and plan the destroy.
func (n *newCluster) existingOn(cli string) {
	p := n.emptyState()
	defer p.verifyBackend()
	p.useCLI(cli)
	p.init()
	p.adoptIntoEmptyState(n.uid)
	p.addEnv("TF_VAR_adopt_only", "false")
	p.plan("adopt-only-off", 0)
	p.apply("adopt-only-off")
	p.requireEmptyPlan("clean")
	p.writeModule("\nvariable \"tags\" {\n  type = map(string)\n}\n")
	writeFile(p.t, filepath.Join(p.dir, "tags_override.tf"), fmt.Sprintf("resource %q \"test\" {\n  tags = var.tags\n}\n", clusterType))
	for _, tags := range []map[string]string{{"cli": testmatrix.CLILabel(cli)}, {}} {
		p.addEnv("TF_VAR_tags", string(mustJSON(p.t, tags)))
		_, plan := p.plan("tag", 0)
		p.requireActions("tag", plan, "update")
		p.apply("tag")
		n.requireTeam("the tag change", tags)
		p.requireEmptyPlan("tagged")
	}
	p.planDestroy("destroy", n.uid)
	n.requireUnchanged("the checks on " + testmatrix.CLILabel(cli))
}

// createAndDestroyOn creates a cluster with another CLI and destroys it while
// it's creating.
func (n *newCluster) createAndDestroyOn(t *testing.T, cli string) {
	t.Helper()
	p := preparePipelineRun(t, "cli", pipelineEngineMirrors[filepath.Base(cli)])
	n.short = p
	defer p.verifyBackend()
	p.writeModule()
	p.useCLI(cli)
	p.init()
	p.stopWhileCreating()
	p.askForNoWorker()
	p.adoptAndDestroyCreating(p.createStillCreating())
}

package realapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"time"
)

// ClearedTaintStep is the result that says whether a taint cleared from a Node
// stayed away. The runner puts a pool taint on the worker, clears it from the
// Node as a controller would once the Node is ready, and changes the pool.
const (
	ClearedTaintStep = poolStep + "cleared-taint"
	// PlatformResult marks a step without a verdict on the provider. Its detail
	// starts with ClearedTaintPutBack or ClearedTaintUnproven.
	PlatformResult       = "NOTE"
	ClearedTaintPutBack  = "put back by the platform"
	ClearedTaintUnproven = "not proven"

	startupPoolSetting   = "pool_check_startup_pool"
	clearedTaintWindow   = time.Minute
	clearedTaintInterval = 5 * time.Second
	clearedTaintGap      = time.Minute
	// Every kubeconfig takes a platform token, and a credential gets ten a minute.
	clearedTaintFetch = 30 * time.Second
)

// PreferNoSchedule keeps the only worker open to the platform's own pods.
var startupTaint = walkthroughTaint{Key: "walkthrough.example.com/startup", Value: "pending", Effect: "PreferNoSchedule"}

// clearedTaint watches one Node from the moment its startup taint is cleared
// until after the pool change. It keeps one kubeconfig, and gets another only
// when the cluster refuses that one. A read of its own that fails leaves the
// result unproven and never fails the run.
type clearedTaint struct {
	nodes            walkthroughNodes
	id, uid          string
	window, interval time.Duration
	download         nodeConfigDownload
	config           nodeConfig
	fetched          time.Time

	// The taint came back before Terraform started, or since then.
	early, back bool
	// reached says the Node has shown the changed pool taint since the edit began.
	reached               bool
	seen                  time.Time
	gap                   time.Duration // the longest time between two good reads
	reads                 int
	before, during, after int    // good reads after the clear, by phase
	lost                  string // why the watch ended without an answer
	lastErr               error

	cancel context.CancelFunc
	done   chan struct{}
}

func (n *walkthroughNodes) watchClearedTaint(id string) *clearedTaint {
	c := &clearedTaint{nodes: *n, id: id}
	for uid, name := range n.seen {
		if name == n.worker {
			c.uid = uid
		}
	}
	wait, err := nodeWait()
	if err == nil {
		c.download, err = n.nodeConfigDownload()
	}
	if err != nil {
		c.lost, c.lastErr = "the watch couldn't start", err
	}
	c.window = min(clearedTaintWindow, wait/4)
	if n.fake {
		c.window = time.Second
	}
	c.interval = min(clearedTaintInterval, c.window/4)
	return c
}

// clear removes the startup taint from the Node and watches whether it comes
// back while nothing changes the pool.
func (c *clearedTaint) clear(ctx context.Context) error {
	var there bool
	for end := time.Now().Add(c.window); c.lost == "" && c.seen.IsZero(); {
		if there = c.read(ctx); !c.seen.IsZero() {
			break
		}
		if !time.Now().Before(end) {
			c.lost = "the Node couldn't be read"
		} else if sleep(ctx, c.interval) != nil {
			return errStopped
		}
	}
	if c.lost != "" {
		return runStopped(ctx)
	}
	if !there {
		return fail("Node %s joined without the pool's taint %s", c.nodes.worker, startupTaint.Key)
	}
	err := errNodeConflict
	for tries := 0; tries < 3 && errors.Is(err, errNodeConflict); tries++ {
		err = replaceNodeTaint(ctx, c.config.path, c.path(), startupTaint, false)
	}
	if err != nil {
		c.lost, c.lastErr = "the taint couldn't be cleared", err
		return runStopped(ctx)
	}
	c.early, c.before = c.watch(ctx, time.Now().Add(c.window))
	return runStopped(ctx)
}

func runStopped(ctx context.Context) error {
	if ctx.Err() != nil {
		return errStopped
	}
	return nil
}

func (c *clearedTaint) path() string { return nodesPath + "/" + url.PathEscape(c.nodes.worker) }

func (c *clearedTaint) over() bool { return c.early || c.back || c.lost != "" }

// watch reads the Node until the taint is back or the time is up. Without a
// time it reads until ctx ends.
func (c *clearedTaint) watch(ctx context.Context, end time.Time) (back bool, reads int) {
	start := c.reads
	for c.lost == "" {
		if c.read(ctx) {
			return true, c.reads - start
		}
		if !end.IsZero() && !time.Now().Before(end) || sleep(ctx, c.interval) != nil {
			break
		}
	}
	return false, c.reads - start
}

// keepWatching starts reading the Node in the background during the pool change.
// The watch stops if it sees the taint return or its context ends. `settle`
// cancels the watch and waits for it to exit.
func (c *clearedTaint) keepWatching(ctx context.Context) {
	if c.over() {
		return
	}
	c.reached = false
	watched, cancel := context.WithCancel(ctx)
	c.cancel, c.done = cancel, make(chan struct{})
	go func() {
		defer close(c.done)
		c.back, c.during = c.watch(watched, time.Time{})
	}()
}

func (c *clearedTaint) settle() {
	if c.cancel != nil {
		c.cancel()
		<-c.done
		c.cancel = nil
	}
}

// close ends the watch and removes its kubeconfig.
func (c *clearedTaint) close() {
	c.settle()
	if err := c.config.clear(); err != nil {
		c.nodes.runner.o.warn("the watch's temporary kubeconfig is still there: %v", err)
	}
}

// read says whether the startup taint is on the Node. A read that fails only
// leaves a gap.
func (c *clearedTaint) read(ctx context.Context) bool {
	node, err := c.get(ctx)
	if err != nil {
		if ctx.Err() == nil {
			c.lastErr = err
		}
		if errors.As(err, new(nodeAccessDenied)) {
			c.lastErr = errors.Join(err, c.config.clear())
		}
		return false
	}
	if node.Metadata.UID == "" || node.Metadata.UID != c.uid {
		c.lost, c.lastErr = "the Node was replaced", nil
		return false
	}
	now := time.Now()
	if !c.seen.IsZero() {
		c.gap = max(c.gap, now.Sub(c.seen))
	}
	c.seen, c.reads = now, c.reads+1
	c.reached = c.reached || hasWalkthroughTaint(node, walkthroughPoolTaint(updatedWorkerPool))
	return slices.ContainsFunc(node.Spec.Taints, func(t walkthroughTaint) bool {
		return t.Key == startupTaint.Key && t.Effect == startupTaint.Effect
	})
}

func (c *clearedTaint) get(ctx context.Context) (walkthroughNode, error) {
	var node walkthroughNode
	if c.config.path == "" {
		if !c.fetched.IsZero() && time.Since(c.fetched) < clearedTaintFetch {
			return node, c.lastErr
		}
		c.fetched = time.Now()
		fetch, cancel := context.WithTimeout(ctx, clearedTaintFetch)
		defer cancel()
		if _, err := c.nodes.refreshNodeConfig(fetch, c.download, c.id, &c.config); err != nil {
			return node, err
		}
	}
	raw, err := workloadKubectl(ctx, c.config.path, "get", c.path(), nil)
	if err != nil {
		return node, err
	}
	return node, json.Unmarshal(raw, &node)
}

// finish watches on for a while once the change has reached the Node, and
// records what the reads showed.
func (c *clearedTaint) finish(ctx context.Context) error {
	c.settle()
	if !c.over() {
		c.back, c.after = c.watch(ctx, time.Now().Add(c.window))
	}
	if err := runStopped(ctx); err != nil {
		return err
	}
	r, node, gap := c.nodes.runner, c.nodes.worker, max(c.gap, time.Since(c.seen))
	unproven := func(why string) {
		if c.lastErr != nil {
			why += ". The last error was: " + c.lastErr.Error()
		}
		r.platformStep(ClearedTaintStep, fmt.Sprintf("%s for taint %s on Node %s: %s", ClearedTaintUnproven, startupTaint.Key, node, why))
	}
	switch {
	case c.early:
		r.platformStep(ClearedTaintStep, fmt.Sprintf("%s: the cleared taint %s was on Node %s again before Terraform started the pool change", ClearedTaintPutBack, startupTaint.Key, node))
	case c.back && c.reached:
		err := fail("the taint %s, cleared from Node %s, was there again when the pool change had reached the Node", startupTaint.Key, node)
		r.failStep(ClearedTaintStep, err)
		return err
	case c.back:
		unproven("it was there again after Terraform started, before the pool change had reached the Node")
	case c.lost != "":
		unproven(c.lost)
	case gap > clearedTaintGap:
		unproven("the Node wasn't read for " + took(gap))
	case c.before == 0 || c.during == 0 || c.after == 0:
		unproven(fmt.Sprintf("good Node reads before, during and after the pool change: %d, %d, %d", c.before, c.during, c.after))
	case !c.reached:
		unproven("the changed pool taint was never seen on the Node")
	default:
		r.passPoolStep(ClearedTaintStep, fmt.Sprintf("the cleared taint %s was absent from Node %s in %d reads before, %d during and %d after the pool change, at most %s apart",
			startupTaint.Key, node, c.before, c.during, c.after, took(gap)))
	}
	return nil
}

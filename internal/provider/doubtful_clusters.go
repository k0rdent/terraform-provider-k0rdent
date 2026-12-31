package provider

import "sync"

// doubtfulClusters is what this process knows of doubtful clusters, by UID. An
// interrupted create_before_destroy replacement leaves two rows with one UID,
// and only one has the mark.
type doubtfulClusters struct {
	mu sync.Mutex
	// marked has the state in the marked row.
	marked map[string]string
	// unwarned has the live state of each cluster under the name of a planned
	// create that knew of no mark. The marked row can be read after that plan.
	unwarned map[string]string
	// created says that this apply came to a create without `allow_replace`.
	created bool
}

func (d *doubtfulClusters) mark(uid, state string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.marked == nil {
		d.marked = map[string]string{}
	}
	d.marked[uid] = state
}

// markOf returns the state in the marked row of the cluster.
func (d *doubtfulClusters) markOf(uid string) (state string, marked bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	state, marked = d.marked[uid]
	return state, marked
}

func (d *doubtfulClusters) planUnwarned(uid, live string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.unwarned == nil {
		d.unwarned = map[string]string{}
	}
	d.unwarned[uid] = live
}

// takeUnwarned returns what planUnwarned left, once.
func (d *doubtfulClusters) takeUnwarned(uid string) (live string, found bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	live, found = d.unwarned[uid]
	delete(d.unwarned, uid)
	return live, found
}

func (d *doubtfulClusters) creates() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.created = true
}

func (d *doubtfulClusters) hasCreated() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.created
}

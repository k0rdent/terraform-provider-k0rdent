package fake

import "strings"

// A security group id carrying renderFailsOnce fails the first render of a
// change to the group, and the first binding of the group to a VPC or a
// cluster. The object settles `failed` with the change committed, as the
// platform leaves it, and the next accepted write renders it again.
const renderFailsOnce = "fake-render-fails-once"

type fabricRender struct {
	failing bool // the current render will fail
	failed  bool // the last render failed
	used    bool // the simulated failure has already occurred
}

// begin starts the render of a change that names these security groups.
func (r *fabricRender) begin(groups ...string) {
	r.failing, r.failed = false, false
	if r.used {
		return
	}
	for _, id := range groups {
		if strings.Contains(id, renderFailsOnce) {
			r.failing, r.used = true, true
			return
		}
	}
}

// settle updates the object's state after rendering. A failed render leaves the
// object in `failed` until the next write.
func (r *fabricRender) settle(state *string, reads *int, name *string) {
	switch {
	case r.failed:
	case r.failing && *state == "updating":
		*reads++
		if *reads > settleAfter {
			*state, *reads = "failed", 0
			r.failing, r.failed = false, true
		}
	default:
		settle(state, reads, name)
	}
}

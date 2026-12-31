package provider

import (
	"context"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"
)

const groupHoldersLeave = "the delete of what the security group is attached to, which holds the group until it's gone"

// releasedByHolders sends a security group's delete again once everything that
// the group is attached to is gone. A group that the configuration names by a
// typed ID has no order with its cluster, so both deletes can start together.
// The platform refuses the group's delete for as long as a holder exists. If a
// holder stays, that refusal is the answer after a short look.
func releasedByHolders(meta *Meta, target clusterTarget, group string, send func(context.Context) (*http.Response, []byte, error)) func(context.Context) (*http.Response, []byte, error) {
	return func(ctx context.Context) (*http.Response, []byte, error) {
		d := heldGroupDelete{meta: meta, target: target, group: group, send: send}
		if err := waitFor(ctx, meta.Wait, groupHoldersLeave, d.attempt); err != nil {
			return nil, nil, err
		}
		return d.resp, d.body, d.err
	}
}

// heldGroupDelete is the delete of a security group that something may still
// hold, with the answer to the last request.
type heldGroupDelete struct {
	meta   *Meta
	target clusterTarget
	group  string
	send   func(context.Context) (*http.Response, []byte, error)

	resp   *http.Response
	body   []byte
	err    error
	waited bool
}

// attempt reports whether the last answer stands.
func (d *heldGroupDelete) attempt(ctx context.Context) (bool, error) {
	if d.waited {
		if d.meta.groupHolders(ctx, d.target, d.group) == holdersLeave {
			return false, nil
		}
		if err := confirmHeldWrite(ctx); err != nil {
			return false, err
		}
	}
	d.resp, d.body, d.err = d.send(ctx)
	if !groupHeld(d.resp, d.body, d.err) {
		return true, nil
	}
	switch d.meta.awaitLeavingHolders(ctx, d.target, d.group) {
	case holdersStay:
		return true, nil
	case holdersGone:
		// They went between the refusal and the look.
		if err := confirmHeldWrite(ctx); err != nil {
			return false, err
		}
		d.resp, d.body, d.err = d.send(ctx)
		// The list leaves out a VPC that is on its way out.
		if len(vpcBindingsOf(d.meta).leftHolding(d.target, d.group)) == 0 || !groupHeld(d.resp, d.body, d.err) {
			return true, nil
		}
	case holdersLeave:
	}
	if !d.waited {
		d.waited = true
		tflog.Info(ctx, "everything that holds the security group is being deleted, so its delete is sent again after that",
			map[string]any{"group": d.group})
	}
	return false, nil
}

// groupHeld is whether the platform refused the delete because something still
// has the group. A failed request isn't such a refusal.
func groupHeld(resp *http.Response, body []byte, err error) bool {
	return err == nil && resp != nil && refusedInUse(resp, body)
}

type groupHolding int

const (
	holdersStay groupHolding = iota
	holdersLeave
	holdersGone
)

// awaitLeavingHolders gives the deletes of the holders in the same run a moment
// to start, but no more than a tenth of the time that this delete has.
func (m *Meta) awaitLeavingHolders(ctx context.Context, target clusterTarget, group string) groupHolding {
	window := m.Wait.ReferenceWindow / 2
	if deadline, bounded := ctx.Deadline(); bounded {
		window = min(window, time.Until(deadline)/10)
	}
	for start := time.Now(); ; {
		now := m.groupHolders(ctx, target, group)
		if now != holdersStay || time.Since(start) >= window || sleepOrCancel(ctx, window/5) != nil {
			return now
		}
	}
}

func (m *Meta) groupHolders(ctx context.Context, target clusterTarget, group string) groupHolding {
	got, err := m.networkScope().Client.ListSecurityGroupAttachments(ctx, target.region, target.project, group)
	switch {
	case err != nil:
		return holdersStay
	case len(got.Attachments) == 0:
		return holdersGone
	case got.Leaving(vpcBindingsOf(m).leftHolding(target, group)):
		return holdersLeave
	default:
		return holdersStay
	}
}

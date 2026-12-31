package provider

import (
	"context"
	"net/http"
	"slices"
	"time"

	vpcapi "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpc"
)

// lostAnswer reports a write that went out and may have been accepted,
// although no answer from the platform shows it.
func (s bindingSubmission) lostAnswer(updating bool) bool {
	if !s.posted || s.accepted || s.waitErr != nil {
		return false
	}
	switch statusOf(s.answer.response) {
	case http.StatusBadGateway, http.StatusGatewayTimeout:
		return updating
	case 0:
		return s.answer.err != nil && !createNeverSent(s.answer.err)
	default:
		return false
	}
}

// recoverBinding reads the VPC after a write that lost its answer, for up to
// createVisibilityWindow. The write replaces the whole list, so a VPC with the
// same UID that holds what was sent is in the state the write asks for. If the
// VPC doesn't show that, the write's own error stands. If the operation's time
// is over, it reads once.
func (r *vpcSecurityGroupsResource) recoverBinding(ctx context.Context, groups []string,
	watch *vpcapi.BindingWatch, sent bindingSubmission, updating bool) bindingSubmission {
	if !sent.lostAnswer(updating) || !watch.HasUID() {
		return sent
	}
	reading, cancel := outliveOperation(ctx, createVisibilityWindow)
	defer cancel()
	pause := min(time.Second, r.meta.Wait.pollInterval())
	for {
		seen, _, err := watch.Reader(true)(reading)
		if err != nil || seen == nil {
			return sent
		}
		if bindingHolds(reading, watch, *seen, groups) {
			sent.accepted, sent.groups, sent.receiptUID, sent.answer.err = true, seen.Groups, seen.UID, nil
			return sent
		}
		if sleepOrCancel(ctx, pause) != nil || reading.Err() != nil {
			return sent
		}
	}
}

// bindingHolds reports whether the VPC has the groups that were sent. An empty
// list asks for the VPC's default group, which the platform names in its place.
func bindingHolds(ctx context.Context, watch *vpcapi.BindingWatch, seen vpcapi.BindingObservation, groups []string) bool {
	mode := vpcapi.BindingExplicit
	if len(groups) == 0 {
		mode = vpcapi.BindingDefault
	}
	shown := watch.DescribeBinding(ctx, seen, mode)
	return shown.DefaultLookupError == nil && slices.Equal(slices.Sorted(slices.Values(shown.Configured)), slices.Sorted(slices.Values(groups)))
}

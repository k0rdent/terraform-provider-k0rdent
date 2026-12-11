package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type defaultGroupState int

const (
	defaultGroupUnknown defaultGroupState = iota
	defaultGroupPresent
	defaultGroupMissing
)

const noDefaultGroupWhy = "From the k0rdent API v1.3.0-rc.4, a VPC with no subnet prefixes, or " +
	"more than 16, has no default security group. The platform won't leave a VPC with no group, " +
	"so it refuses to take that VPC's groups off."

func vpcDefaultGroup(ctx context.Context, meta *Meta, target clusterTarget, vpc string) defaultGroupState {
	if meta == nil || meta.Client == nil {
		return defaultGroupUnknown
	}
	p := cappedPager(OffsetPageLimit)
	client := meta.vpcScope().Client
	return defaultGroupStatus(client.HasDefaultGroupForVPC(ctx, target.region, target.project, vpc, p.size, p.maxPages))
}

func defaultGroupStatus(found bool, err error) defaultGroupState {
	switch {
	case err != nil:
		return defaultGroupUnknown
	case found:
		return defaultGroupPresent
	default:
		return defaultGroupMissing
	}
}

// CONFLICT_IN_USE is shared with other refusals, so only the message tells this one apart.
func refusedForNoDefault(resp *http.Response, body []byte) bool {
	var apiErr *k0rdent.APIError
	return resp != nil && resp.StatusCode == http.StatusConflict &&
		errors.As(k0rdent.CheckResponse(resp, body), &apiErr) &&
		strings.Contains(apiErr.Message, "no default security group to fall back to")
}

func (l *bindingLedger) leftOnVPC(target clusterTarget, vpc string, groups []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.left == nil {
		l.left = map[string][]string{}
	}
	for _, g := range groups {
		key := bindingKey(target, g)
		if !slices.Contains(l.left[key], vpc) {
			l.left[key] = append(l.left[key], vpc)
		}
	}
}

func (l *bindingLedger) leftHolding(target clusterTarget, group string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.left[bindingKey(target, group)])
}

func warnLeftBound(diags *diag.Diagnostics, vpc string, groups []string) {
	diags.AddWarning(
		"Left the security groups on a VPC with no default group",
		redactDiagnosticText(fmt.Sprintf("%q has no default security group to fall back to. %s So %s "+
			"stay bound to %q and keep filtering it until the VPC is deleted with its cluster or "+
			"instance group, and this resource was only dropped from state. A delete of one of "+
			"those groups in this run waits for the VPC to go.",
			vpc, noDefaultGroupWhy, groupList(groups), vpc)),
	)
}

func releasedByLeftVPCs(meta *Meta, target clusterTarget, group string, send func(context.Context) (*http.Response, []byte, error)) func(context.Context) (*http.Response, []byte, error) {
	return func(ctx context.Context) (*http.Response, []byte, error) {
		var resp *http.Response
		var body []byte
		var sendErr error
		left := vpcBindingsOf(meta).leftHolding(target, group)
		what := fmt.Sprintf("the teardown of the cluster or instance group that owns the VPC %s, "+
			"which holds the group until it's deleted because it has no default group to fall back to",
			strings.Join(left, ", "))
		waited := false
		waitErr := waitFor(ctx, meta.Wait, what, func(ctx context.Context) (bool, error) {
			if err := confirmHeldWrite(ctx); err != nil {
				return false, err
			}
			resp, body, sendErr = send(ctx)
			refusedByLeft := sendErr == nil && resp != nil && resp.StatusCode == http.StatusConflict &&
				heldOnlyBy(ctx, meta, target, group, left)
			if !refusedByLeft {
				return true, nil
			}
			if !waited {
				waited = true
				tflog.Info(ctx, "the security group is held by a VPC this destroy left it on, so the "+
					"delete is sent again once that VPC goes", map[string]any{"group": group, "vpcs": left})
			}
			return false, nil
		})
		if waitErr != nil {
			return nil, nil, waitErr
		}
		return resp, body, sendErr
	}
}

func heldOnlyBy(ctx context.Context, meta *Meta, target clusterTarget, group string, vpcs []string) bool {
	if len(vpcs) == 0 {
		return false
	}
	got, err := meta.networkScope().Client.ListSecurityGroupAttachments(ctx, target.region, target.project, group)
	return err == nil && got.HeldOnlyByVPCs(vpcs)
}

package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"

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

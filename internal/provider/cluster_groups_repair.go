package provider

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// clusterGroupsExecutionKey records the execution ID of an accepted
// `security_groups` change. Retry the list only if the cluster failed in that
// execution. The platform accepts group changes on any failed cluster and then
// reports it as active, which can mask an unrelated failure.
var clusterGroupsExecutionKey = privateKey[string]{"groups_execution", "the cluster's unfinished security group change"}

// clusterGroupsUnansweredKey records a `security_groups` change that a stopped
// run sent without learning what became of it. The next refresh settles it.
var clusterGroupsUnansweredKey = privateKey[unansweredGroups]{"groups_unanswered", "the cluster's unanswered security group change"}

// unansweredGroups is what a later read needs to tell the lost change from
// another operation: the operation before it, the list sent, when it was sent,
// and when the run gave up on the answer. A silent platform can hold the
// request for many minutes before that.
type unansweredGroups struct {
	UID    string    `json:"uid"`
	Before string    `json:"before"`
	Groups []string  `json:"groups"`
	Asked  time.Time `json:"asked"`
	Lost   time.Time `json:"lost"`
}

// unansweredStartWindow is how far outside the request the operation it started
// may be. It leaves room for clocks that differ. An operation outside it isn't
// taken for the change.
const unansweredStartWindow = 5 * time.Minute

// startedBy checks whether the cluster's UID, execution ID, start time, and
// security groups are consistent with the unanswered change.
func (g unansweredGroups) startedBy(now clusterNow, live []string) bool {
	return now.found && now.uid == g.UID && now.execution != "" && now.execution != g.Before &&
		!now.started.Before(g.Asked.Add(-unansweredStartWindow)) && !now.started.After(g.Lost.Add(unansweredStartWindow)) &&
		slices.Equal(live, g.Groups)
}

type clusterGroupsPatchKey struct{}

func (now clusterNow) failedIn(execution string) bool {
	return execution != "" && now.found && now.state == k0rdent.ClusterStateFailed && now.execution == execution
}

func (now clusterNow) updatingIn(execution string) bool {
	return execution != "" && now.found && now.state == k0rdent.ClusterStateUpdating && now.execution == execution
}

// refreshGroupsExecution keeps the record while the group change is running or
// failed, and settles a change whose outcome a stopped run couldn't read. It
// doesn't record changes made outside Terraform. The platform omits the
// operation type, so guessing could mask a different failure.
func refreshGroupsExecution(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse, now clusterNow, live []string) {
	recorded, known := clusterGroupsExecutionKey.get(ctx, req.Private)
	if lost, asked := clusterGroupsUnansweredKey.get(ctx, req.Private); asked && now.execution != lost.Before {
		if lost.startedBy(now, live) {
			recorded, known = now.execution, true
			resp.Diagnostics.Append(clusterGroupsExecutionKey.set(ctx, resp.Private, recorded)...)
		}
		resp.Diagnostics.Append(clusterGroupsUnansweredKey.clear(ctx, resp.Private)...)
	}
	if known && !now.failedIn(recorded) && !now.updatingIn(recorded) {
		resp.Diagnostics.Append(clusterGroupsExecutionKey.clear(ctx, resp.Private)...)
	}
}

// groupsToSend is the planned list, or for a repair with the attribute left
// out, the list the platform committed and couldn't apply.
func (u *clusterUpdate) groupsToSend() types.List {
	if u.plan.SecurityGroups.IsNull() || u.plan.SecurityGroups.IsUnknown() {
		return u.prior.SecurityGroups
	}
	return u.plan.SecurityGroups
}

// recordUnansweredGroups checks once for evidence that the platform accepted a
// group change after the response was lost. It looks for an operation started
// since the last read and a cluster group list matching the request. Failed
// clusters accept only group changes. For other clusters, the list must also
// have changed. The read has its own timeout in case the update timed out. If
// a stopped run can't settle it, the next refresh does.
func (u *clusterUpdate) recordUnansweredGroups(ctx context.Context, before clusterNow, held types.List, asked time.Time) {
	readCtx, cancel := outliveOperation(ctx, 30*time.Second)
	defer cancel()
	reader := cluster.Client{Wire: u.h.client.ClientInterface}
	sent := u.groupsToSend()
	if before.state != k0rdent.ClusterStateFailed && held.Equal(sent) {
		return
	}
	got, _, _, err := sdkResult(reader.GetCluster(readCtx, u.h.target.region, u.h.target.project, u.h.id, nil))
	if err != nil || got == nil {
		u.recordUnsettledGroups(ctx, before, sent, asked)
		return
	}
	now := snapshotOfCluster(*got)
	if ctx.Err() != nil && now.uid == before.uid && now.execution == before.execution {
		// The platform may still be working on the request.
		u.recordUnsettledGroups(ctx, before, sent, asked)
		return
	}
	live, diags := types.ListValueFrom(readCtx, types.StringType, got.SecurityGroups)
	if diags.HasError() || now.uid != before.uid || now.execution == "" || now.execution == before.execution ||
		!live.Equal(sent) {
		return
	}
	u.groupsExecution = now.execution
	u.resp.Diagnostics.Append(clusterGroupsExecutionKey.set(readCtx, u.resp.Private, now.execution)...)
}

func (u *clusterUpdate) recordUnsettledGroups(ctx context.Context, before clusterNow, sent types.List, asked time.Time) {
	recordCtx := context.WithoutCancel(ctx)
	groups, diags := optionalStringList(recordCtx, sent)
	if u.resp.Diagnostics.Append(diags...); diags.HasError() || groups == nil {
		return
	}
	u.resp.Diagnostics.Append(clusterGroupsUnansweredKey.set(recordCtx, u.resp.Private,
		unansweredGroups{UID: before.uid, Before: before.execution, Groups: *groups, Asked: asked.UTC(), Lost: time.Now().UTC()})...)
}

// addUnknownFailure refuses groups for a cluster whose failure this state
// can't name, and says how to finish a group change without the provider.
func (u *clusterUpdate) addUnknownFailure() {
	u.resp.Diagnostics.AddError("The provider can't tell that a security group change is what failed", redactDiagnosticText(fmt.Sprintf(
		"%q is `failed`, and this state records no failed `security_groups` change for it. That happens when the change was made "+
			"outside Terraform, by an apply that was killed, before a provider upgrade, or before an import. The platform reports a failed "+
			"cluster `active` after any group change, even if a create or an upgrade is what failed, so nothing was sent.\n\n"+
			"If a group change is what failed, the cluster doesn't need to be replaced. Send the list again through the API: "+
			"%s. Plan again once the "+
			"cluster is `active`.\n\nIf something else failed, take the `security_groups` change out of the configuration. "+
			"The next plan says what can be done about that failure.",
		u.h.id, groupsRequest(u.h.target, u.h.id, u.groupsToSend()))))
}

func groupsRequest(target clusterTarget, id string, groups types.List) string {
	path := k0rdent.Operations["updateCluster"].Route().Path(map[string]string{
		"region": target.region, "project": target.project, "id": id,
	})
	return fmt.Sprintf("PATCH %s with the body {\"securityGroups\": [%s]}", path, quotedList(groups))
}

// unknownFailureAdvice lists the current security groups before recommending
// replacement when state doesn't identify the failed operation. If the cluster
// has no groups, the advice appears only when the configuration sets
// `security_groups`.
func unknownFailureAdvice(target clusterTarget, id string, configured bool, held types.List) string {
	if !configured && len(held.Elements()) == 0 {
		return ""
	}
	return fmt.Sprintf("If a `security_groups` change is what failed, the cluster doesn't need to be replaced. Send the list again "+
		"through the API: %s. Plan again once the cluster is `active`. Don't send it if something else failed, because the "+
		"platform reports a failed cluster `active` after any group change. ", groupsRequest(target, id, held))
}

func quotedList(list types.List) string {
	var ids []string
	for _, v := range list.Elements() {
		ids = append(ids, v.String())
	}
	return strings.Join(ids, ", ")
}

func warnGroupsRepair(diags *diag.Diagnostics, id string, held, configured types.List) {
	detail := "The plan sends the configured `security_groups` again."
	if configured.IsNull() {
		detail = "`security_groups` isn't configured, so the plan sends the list the platform holds again: [" + quotedList(held) +
			"]. To take groups off instead, set `security_groups` to the list to keep. An empty list takes them all off."
	}
	diags.AddWarning("The last change to the cluster failed", redactDiagnosticText(fmt.Sprintf(
		"The platform couldn't apply the last `security_groups` change to %q, so the list it holds isn't in force. %s "+
			"If that fails too, the apply reports the platform's reason.", id, detail)))
}

func warnGroupsCancelled(diags *diag.Diagnostics, id string) {
	diags.AddWarning("The cluster's security group change was cancelled", redactDiagnosticText(fmt.Sprintf(
		"%q holds the new `security_groups`, but they aren't in force, and the cluster stays `failed` until groups are sent again. "+
			"A cancelled change isn't planned again by itself. To finish it, or to go back, apply another `security_groups` list. "+
			"The platform takes that change on this cluster and returns it to `active`.", id)))
}

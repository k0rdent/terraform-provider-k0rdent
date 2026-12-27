package provider

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// clusterGroupsExecutionKey holds the execution of the last `security_groups`
// change, from its acceptance until it lands. A cluster that failed in that
// execution is repaired by sending groups again. The platform takes groups on
// any failed cluster and then reads it active, whatever had failed, so no
// other failure may be answered that way.
var clusterGroupsExecutionKey = privateKey[string]{"groups_execution", "the cluster's unfinished security group change"}

type clusterGroupsPatchKey struct{}

func (now clusterNow) failedIn(execution string) bool {
	return execution != "" && now.found && now.state == k0rdent.ClusterStateFailed && now.execution == execution
}

func (now clusterNow) updatingIn(execution string) bool {
	return execution != "" && now.found && now.state == k0rdent.ClusterStateUpdating && now.execution == execution
}

// refreshGroupsExecution keeps the record while that change runs or stands
// failed. A group change made outside Terraform is never recorded: the platform
// names no operation type, and a wrong guess would hide another failure.
func refreshGroupsExecution(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse, now clusterNow) {
	recorded, known := clusterGroupsExecutionKey.get(ctx, req.Private)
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

// recordUnansweredGroups looks once for a group change whose answer was lost.
// The platform took it if an operation started since the last read and the
// cluster now holds the list sent. A failed cluster takes no other change, and
// on any other cluster the list also has to have moved. The read has its own
// time, in case the update's ran out.
func (u *clusterUpdate) recordUnansweredGroups(ctx context.Context, before clusterNow, held types.List) {
	readCtx, cancel := outliveOperation(ctx, 30*time.Second)
	defer cancel()
	reader := cluster.Client{Wire: u.h.client.ClientInterface}
	got, _, _, err := sdkResult(reader.GetCluster(readCtx, u.h.target.region, u.h.target.project, u.h.id, nil))
	if err != nil || got == nil {
		return
	}
	now, sent := snapshotOfCluster(*got), u.groupsToSend()
	live, diags := types.ListValueFrom(readCtx, types.StringType, got.SecurityGroups)
	if diags.HasError() || now.uid != before.uid || now.execution == "" || now.execution == before.execution ||
		!live.Equal(sent) || before.state != k0rdent.ClusterStateFailed && held.Equal(sent) {
		return
	}
	u.groupsExecution = now.execution
	u.resp.Diagnostics.Append(clusterGroupsExecutionKey.set(readCtx, u.resp.Private, now.execution)...)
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

// unknownFailureAdvice goes before the advice to replace a failed cluster whose
// failure this state can't name. It gives the list the platform holds, which is
// the one that failed. A cluster that holds no groups gets the advice only when
// its configuration sets `security_groups`.
func unknownFailureAdvice(target clusterTarget, id string, configured bool, held types.List) string {
	if !configured && len(held.Elements()) == 0 {
		return ""
	}
	return fmt.Sprintf("If a `security_groups` change is what failed, the cluster doesn't need to be replaced. Send the list again "+
		"through the API: %s. Plan again once the cluster is `active`. Don't send it if something else failed, because the "+
		"platform reports a failed cluster `active` after any group change. ", groupsRequest(target, id, held))
}

func (u *clusterUpdate) unknownFailureAdvice() string {
	if ownCreateFailure(u.record, u.confirmation, false) {
		return ""
	}
	return unknownFailureAdvice(u.h.target, u.h.id, !u.plan.SecurityGroups.IsUnknown(), u.observed.SecurityGroups)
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

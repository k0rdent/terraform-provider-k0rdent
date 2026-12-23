package provider

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// keptFillReserveMax caps the end of a kept create's budget that its wait
// leaves for recording what it kept.
const keptFillReserveMax = 10 * time.Second

// keptFillReserve holds back the end of a create's budget under
// `on_create_timeout = "keep"`: a tenth of the time left when the wait
// begins, at most keptFillReserveMax. The wait and the verdict run against
// the earlier deadline, so a create kept when its wait stops can still read
// what the next refresh would, before the user's own deadline. Nothing is
// read after it. The cap keeps the shortened wait negligible against the
// 3h a cluster create is given by default (DefaultLongOperationTimeout). The
// timeout warning and the error a stopped wait quotes both say it ended early.
func keptFillReserve(ctx context.Context, keep bool) (context.Context, context.CancelFunc) {
	deadline, bounded := ctx.Deadline()
	if !keep || !bounded {
		return ctx, func() {
			// No reserve was held back: ctx is returned as it came, with nothing to release.
		}
	}
	reserve := min(time.Until(deadline)/10, keptFillReserveMax)
	return context.WithDeadline(ctx, deadline.Add(-reserve))
}

type clusterCreateRecovery struct {
	keep, adoptOnly bool
	waitErr         error
}

// kept reports a create whose cluster is kept when it stops unsettled: under
// `on_create_timeout = "keep"`, or after an interrupt.
func (r clusterCreateRecovery) kept(ctx context.Context) bool {
	return r.keep || waitInterrupted(r.waitErr) || interruptedRun(ctx)
}

// recordKeptCluster records, for a create kept without becoming ready, what
// a refresh projects from the last answer that proved the cluster: the
// fields read from that answer, and the Kubernetes version and VPC a refresh
// reads besides. Without it the first refresh-only plan after the apply
// would report them all as changed. A readback that read the cluster already
// projected it. Otherwise the wait's last answer is projected here. Under
// `keep`, a timeout reads the version and VPC inside the reserve. After an
// interrupt, or once the budget is spent, nothing is read: those two stay
// null for the next refresh, as does any field whose lookup fails, with a
// warning that names them. That includes a readback the run interrupted
// after the wait saw `active`, which records the unmanaged pool counts from
// that active read. A create that stops without being kept records only its
// pool sets, with recordTaintedPoolSets.
func (c clusterCreate) recordKeptCluster(ctx context.Context, target clusterTarget, recovery clusterCreateRecovery, v createVerdict, record *createRecord) {
	if v.clear || v.project {
		return
	}
	if !recovery.kept(ctx) {
		c.recordTaintedPoolSets(ctx)
		return
	}
	if v.diagnostics.HasError() || v.unresolved && ctx.Err() == nil {
		return
	}
	observed, resp := c.observed, c.resp
	out := observed.projected
	if out == nil {
		if observed.held == nil {
			return
		}
		var m clusterModel
		if ctx.Err() != nil {
			m, _ = c.r.heldClusterModel(ctx, *observed.held, c.model, resp.Private)
		} else {
			var ds diag.Diagnostics
			m, ds = c.r.model(ctx, clusterObservationAt{target, observed.held}, c.model, false, resp.Private)
			warnKeptReadsFailed(m, ds, &resp.Diagnostics)
		}
		out = &m
	}
	for name, value := range map[string]attr.Value{
		nameAPIEndpoint:          out.APIEndpoint,
		nameClusterCACertificate: out.ClusterCACertificate,
		resolvedClusterType:      out.ClusterTypeResolved,
		nameKubernetesVersion:    out.KubernetesVersion,
		nameNodeCount:            out.NodeCount,
		nameSelfLink:             out.SelfLink,
		"vpc":                    out.VPC,
	} {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(name), value)...)
	}
	resp.Diagnostics.Append(recordReadPoolSets(ctx, c.model, *out, &resp.State)...)
	if v.unresolved && out.State.ValueString() == settledState && observed.held != nil {
		// A readback the run interrupted after the wait read the cluster
		// `active`: that read already gives the unmanaged pools' counts a
		// refresh records, so they're recorded from it without a request.
		resp.Diagnostics.Append(recordUnmanagedPoolCounts(ctx, resp.Private, *out, observed.held)...)
	}
	resp.Diagnostics.Append(recordFailed(ctx, resp.Private, out.State.ValueString(), out.failed)...)
	record.observeTag(out.uid, out.createToken)
}

// recordTaintedPoolSets records, for a create that stops without being kept,
// such as one that reaches its default timeout, the pool sets the plan left
// unknown as the last answer that proved the cluster reports them: the
// readback's, or else the wait's. The row is tainted, and the next refresh
// would read the same sets. Nothing is sent, since the deadline may have
// passed, and without such an answer the sets stay null. The wait's answer
// gives its pools alone, so they're recorded even when another of its
// fields, such as a CA certificate that doesn't decode, can't be.
func (c clusterCreate) recordTaintedPoolSets(ctx context.Context) {
	out := c.observed.projected
	if out == nil {
		if c.observed.held == nil {
			return
		}
		reported, diags := reportedNodePools(ctx, *c.observed.held)
		pools, d := types.MapValueFrom(ctx, clusterNodePoolObjectType(), reported)
		if diags.Append(d...); diags.HasError() {
			return
		}
		out = &clusterModel{NodePool: pools}
	}
	c.resp.Diagnostics.Append(recordReadPoolSets(ctx, c.model, *out, &c.resp.State)...)
}

// recordReadPoolSets records, for each pool whose `labels` or
// `effective_taints` the plan left unknown, the set the answer reports. A
// create that may bind to a later version or claim an existing cluster plans
// them unknown, and a refresh reads them from the cluster.
func recordReadPoolSets(ctx context.Context, planned, read clusterModel, state *tfsdk.State) diag.Diagnostics {
	var diags diag.Diagnostics
	if !hasKnownValue(planned.NodePool) || !hasKnownValue(read.NodePool) {
		return diags
	}
	reported := read.NodePool.Elements()
	for id, value := range planned.NodePool.Elements() {
		pool, isPlanned := value.(types.Object)
		got, isRead := reported[id].(types.Object)
		if !isPlanned || !isRead || !hasKnownValue(pool) || !hasKnownValue(got) {
			continue
		}
		for _, name := range []string{nameLabels, nameEffectiveTaints} {
			if pool.Attributes()[name].IsUnknown() {
				diags.Append(state.SetAttribute(ctx, path.Root(nameNodePool).AtMapKey(id).AtName(name), got.Attributes()[name])...)
			}
		}
	}
	return diags
}

// warnKeptReadsFailed warns when the reads a kept cluster create makes inside
// its reserve fail, such as a VPC lookup that outlasts it, and leave fields
// unset. It names those fields and quotes what the reads reported. The next
// refresh-only plan reports them as changed until a refresh reads them.
func warnKeptReadsFailed(m clusterModel, ds diag.Diagnostics, diags *diag.Diagnostics) {
	if len(ds) == 0 {
		return
	}
	var unset []string
	for _, f := range []struct {
		name  string
		value attr.Value
	}{{nameKubernetesVersion, m.KubernetesVersion}, {"vpc", m.VPC}} {
		if f.value.IsNull() || f.value.IsUnknown() {
			unset = append(unset, "`"+f.name+"`")
		}
	}
	if len(unset) == 0 {
		return
	}
	var why []string
	for _, d := range ds {
		why = append(why, d.Summary()+": "+d.Detail())
	}
	diags.AddWarning("Some of the kept cluster's fields wait for the next refresh",
		redactDiagnosticText(fmt.Sprintf("Reading what a refresh records for the kept cluster failed, so state leaves %s unset. "+
			"The next refresh reads them, and until it does a refresh-only plan reports them as changed.\n\n%s",
			strings.Join(unset, " and "), strings.Join(why, "\n\n"))))
}

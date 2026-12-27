package cluster

import (
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instance"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/lifecycle"
)

// FromWire converts a generated cluster into an observation, widening node
// counts to int64 and moving pools, progress, instances, and the operation into
// provider types. A nil pools slice stays nil.
func FromWire(c k0rdent.Cluster) Observation {
	out := Observation{clusterFields: clusterFields(c), NodeCount: widen(c.NodeCount), Operation: lifecycle.FromWire(c.Operation)}
	out.clusterFields.NodeCount = nil
	out.clusterFields.NodePools = nil
	out.clusterFields.Operation = nil
	if c.NodePools != nil {
		out.NodePools = make([]Pool, len(c.NodePools))
		for i, pool := range c.NodePools {
			view := Pool{clusterNodePoolFields: clusterNodePoolFields(pool), NodeCount: int64(pool.NodeCount),
				TargetNodeCount: widen(pool.TargetNodeCount)}
			view.clusterNodePoolFields.Progress = nil
			view.Progress = progressFromWire(pool.Progress)
			if raw := pool.Instances; raw != nil {
				view.clusterNodePoolFields.Instances = nil
				view.Instances = &PoolInstances{
					Instances: instancesFromWire(raw.Instances), NextPageToken: raw.NextPageToken,
				}
			}
			out.NodePools[i] = view
		}
	}
	return out
}

func instancesFromWire(rows *[]k0rdent.Instance) *[]instance.Observation {
	if rows == nil {
		return nil
	}
	var views []instance.Observation
	if *rows != nil {
		views = make([]instance.Observation, len(*rows))
		for i, row := range *rows {
			views[i] = instance.FromWire(row)
		}
	}
	return &views
}

func progressFromWire(progress *k0rdent.ClusterNodePoolProgress) *NodePoolProgress {
	if progress == nil {
		return nil
	}
	view := &NodePoolProgress{NodesReady: widen(progress.NodesReady)}
	if counts := progress.Servers; counts != nil {
		view.Servers = &PoolServerCounts{Acquiring: int64(counts.Acquiring), Deprovisioning: int64(counts.Deprovisioning),
			Failed: int64(counts.Failed), Provisioned: int64(counts.Provisioned), Provisioning: int64(counts.Provisioning),
			Releasing: int64(counts.Releasing), Total: int64(counts.Total)}
	}
	return view
}

func widen(n *int) *int64 {
	if n == nil {
		return nil
	}
	return new(int64(*n))
}

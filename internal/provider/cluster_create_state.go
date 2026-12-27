package provider

import (
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

// clusterCreate is one cluster Create in progress: the configuration it
// creates, what the create has observed, and the response it fills in.
type clusterCreate struct {
	r        *clusterResource
	model    clusterModel
	observed *clusterCreateObservation
	resp     *resource.CreateResponse
}

// claim is this create's claim of the held cluster.
func (c clusterCreate) claim(h heldCluster) clusterClaim {
	return clusterClaim{r: c.r, h: h, plan: c.model, observed: c.observed}
}

package provider

import (
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

type clusterCreate struct {
	r        *clusterResource
	model    clusterModel
	observed *clusterCreateObservation
	resp     *resource.CreateResponse
}

func (c clusterCreate) claim(h heldCluster) clusterClaim {
	return clusterClaim{r: c.r, h: h, plan: c.model, observed: c.observed}
}

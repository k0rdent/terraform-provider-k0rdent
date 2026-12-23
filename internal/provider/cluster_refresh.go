package provider

import (
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

type clusterRefresh struct {
	r     *clusterResource
	h     heldCluster
	prior clusterModel
	req   resource.ReadRequest
	resp  *resource.ReadResponse
}

package provider

import (
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

// clusterRefresh is one cluster Read: the cluster it holds, the state it
// refreshes from, and the request and response it reads and writes.
type clusterRefresh struct {
	r     *clusterResource
	h     heldCluster
	prior clusterModel
	req   resource.ReadRequest
	resp  *resource.ReadResponse
}

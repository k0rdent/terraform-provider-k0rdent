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
	// fromOld is set for a row that v0.1.0 saved and this version hasn't.
	fromOld bool
	// uidTakeoverWithoutToken is an adopt-only apply with a matching adopt_uid
	// and no configured create_token.
	uidTakeoverWithoutToken bool
}

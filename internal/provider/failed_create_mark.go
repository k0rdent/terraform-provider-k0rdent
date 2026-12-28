package provider

import (
	"github.com/hashicorp/terraform-plugin-framework/path"
)

// The replacement guard exempts only this computed path.
var failedCreateReplacementPath = path.Root(nameState)

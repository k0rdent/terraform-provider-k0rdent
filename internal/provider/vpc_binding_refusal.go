package provider

import (
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
)

const notBound = "Could not attach the security groups to the VPC"

func (v bindingVPC) addMissing(diags *diag.Diagnostics) {
	diags.AddAttributeError(path.Root("vpc"), fmt.Sprintf("%s because VPC %q doesn't exist", notBound, v.id),
		fmt.Sprintf("VPC %q doesn't exist in project %q of region %q. If its owner's teardown started, run "+
			"`terraform destroy` to finish it. Otherwise check the VPC id in `vpc`. Nothing was sent.", v.id, v.target.project, v.target.region))
}

// addAnother rejects a VPC whose UID differs from the recorded UID. before
// identifies where the original UID was observed, such as during planning.
func (v bindingVPC) addAnother(diags *diag.Diagnostics, before, held, now string) {
	diags.AddAttributeError(path.Root("vpc"), notBound+" because it's another VPC now",
		fmt.Sprintf("%s VPC %q with UID %q, and its UID is %q now. Nothing was sent. Plan again to see the groups it has.",
			before, v.id, held, now))
}

func (v bindingVPC) addNoUID(diags *diag.Diagnostics) {
	diags.AddAttributeError(path.Root("vpc"), notBound+" because it has no UID",
		fmt.Sprintf("The platform reports no UID for VPC %q. Another VPC can get the same id later, and only the UID tells the two apart. "+
			"Nothing was sent. Look at the VPC in the console or the CLI, and apply again once it has a UID.", v.id))
}

func (v bindingVPC) addGoingAway(diags *diag.Diagnostics, state string) {
	diags.AddAttributeError(path.Root("vpc"), notBound+" because it's being deleted",
		fmt.Sprintf("The platform reports VPC %q as `%s`. Nothing was sent. Plan again once it's gone, or name another VPC.", v.id, state))
}

// reportNotBound says why a create has no binding, if the VPC changed after the
// create had read it. It reports false for every other error.
func (v bindingVPC) reportNotBound(diags *diag.Diagnostics, sent bindingSubmission, err error) bool {
	var another anotherObject
	var unsettled unsettledVPC
	gone := errors.Is(err, errDeleteTargetGone)
	replaced := errors.As(err, &another)
	leaving := errors.As(err, &unsettled) && goingAway(unsettled.state)
	switch {
	case !gone && !replaced && !leaving:
		return false
	case sent.posted:
		said := "This create tried to send the groups to VPC %q before that. The provider couldn't confirm whether the platform took the request"
		if sent.accepted {
			said = "This create had sent the groups to VPC %q before that. The platform's answer doesn't show which VPC has them"
		}
		diags.AddAttributeError(path.Root("vpc"), "The VPC changed while its security groups were being attached",
			fmt.Sprintf(said+", so this state holds no binding. "+
				"Look at the VPC's groups in the console or the CLI, and plan again.\n\n%s", v.id, err))
	case gone:
		v.addMissing(diags)
	case leaving:
		v.addGoingAway(diags, unsettled.state)
	case another.now == "":
		v.addNoUID(diags)
	default:
		v.addAnother(diags, "This create first read", another.held, another.now)
	}
	return true
}

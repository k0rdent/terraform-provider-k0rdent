# Takes every id form `terraform import` does. A peering is addressed under
# its local VPC. The first command below names that VPC, the second names the
# scope too.
#
# If a retry plans a create, the plan lists peerings under `vpc` and warns
# when one has the planned ID or the same `remote_vpc` direction. It checks
# direction even when the planned ID is unknown. No match or a failed list
# leaves the plan unchanged. Terraform plans to replace a peering this state
# holds tainted.
import {
  to = k0rdent_vpc_peering.example
  id = "us-texas-1/cp-production/vpc-training/to-inference"
}

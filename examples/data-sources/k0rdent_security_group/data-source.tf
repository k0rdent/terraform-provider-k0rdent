# One security group by name.

data "k0rdent_security_group" "shared_ingress" {
  id = "shared-ingress"
}

# Warn if this is a VPC's default group (owner_kind = "vpc"). Those can't be
# changed and only bind to their own VPC.
check "group_is_ours" {
  assert {
    condition     = data.k0rdent_security_group.shared_ingress.owner_kind == null
    error_message = "shared-ingress is the default group of VPC ${coalesce(data.k0rdent_security_group.shared_ingress.owner_id, "unknown")} and is read-only here."
  }
}

# Read the platform's default group when it's attached to this VPC.
# If the VPC has already gone during an interrupted destroy, run
# terraform destroy -refresh=false to finish the teardown.
data "k0rdent_vpc" "training" {
  id = "training-vpc"
}

data "k0rdent_security_groups" "training" {
  region  = data.k0rdent_vpc.training.region
  project = data.k0rdent_vpc.training.project
}

locals {
  training_default_group_id = one([
    for group in data.k0rdent_security_groups.training.security_groups : group.id
    if group.owner_kind == "vpc" && contains(data.k0rdent_vpc.training.security_groups, group.id)
  ])
}

# Use the group already read above as a fallback for the lookup. Its rules
# stay out of the output when the VPC has no attached default group.
data "k0rdent_security_group" "training_default" {
  id = coalesce(local.training_default_group_id, data.k0rdent_security_group.shared_ingress.id)
}

# One line per rule, in match order. Empty when the default group is detached.
output "training_default_rules" {
  description = "Ingress and egress rules on the training VPC's attached default group."
  value = local.training_default_group_id == null ? [] : concat(
    [for r in data.k0rdent_security_group.training_default.ingress : "in:  ${r.action} ${r.protocol} ${r.source_prefix} to ${r.destination_prefix}"],
    [for r in data.k0rdent_security_group.training_default.egress : "out: ${r.action} ${r.protocol} ${r.source_prefix} to ${r.destination_prefix}"],
  )
}

# To see every group that applies to a VPC, read this instead.
data "k0rdent_effective_security_groups" "vpc" {
  object_kind = "vpc"
  object_id   = "training-vpc"
}

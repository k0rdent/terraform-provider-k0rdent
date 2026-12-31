# Service accounts in an organization and its projects, and the roles each holds.
# The caller needs the `iam-admin` role on the organization.

data "k0rdent_service_accounts" "all" {
  organization_id = "org-ml-platform"
}

output "roles_by_account" {
  description = "Assigned role names indexed by service account."
  value = {
    for sa in data.k0rdent_service_accounts.all.service_accounts :
    "${sa.display_name} (${sa.scope} ${sa.scope_id})" => sa.roles
  }
}

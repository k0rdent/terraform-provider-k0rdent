# The roles a project binding can take, and which service accounts hold a role
# that the project role list doesn't include. To read roles, the caller needs
# `iam-viewer` or `iam-admin` on the organization. To read service accounts,
# the caller needs `iam-admin` on the organization.

data "k0rdent_roles" "project" {
  organization_id = "org-ml-platform"
  scope           = "project"
}

data "k0rdent_service_accounts" "production" {
  organization_id = "org-ml-platform"
  scope           = "project"
  scope_id        = "cp-production"
}

# For each service account, the roles it holds that aren't in the list.
# Accounts with none are left out.
output "unknown_roles" {
  description = "Assigned roles whose definitions were not returned."
  value = {
    for sa in data.k0rdent_service_accounts.production.service_accounts :
    sa.id => setsubtract(sa.roles, data.k0rdent_roles.project.ids)
    if length(setsubtract(sa.roles, data.k0rdent_roles.project.ids)) > 0
  }
}

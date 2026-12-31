data "k0rdent_project_quota" "team" {
  organization_id = "org-example"
  project_id      = "team-a"
}

# `headroom` is the smaller remaining node count across enforced quotas.
# `binding_scope` identifies the scope that limits headroom. If neither scope
# enforces a node count quota, the output's `nodes` and `binding_on` are null.
output "node_headroom" {
  description = "Effective node headroom across enforced organization and project scopes, with binding_on naming the scope that binds."
  value = {
    nodes      = try(data.k0rdent_project_quota.team.dimensions["node_count"].headroom, null)
    binding_on = try(data.k0rdent_project_quota.team.dimensions["node_count"].binding_scope, null)
  }
}

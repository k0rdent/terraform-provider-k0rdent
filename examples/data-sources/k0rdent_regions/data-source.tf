# The regions you can use.
data "k0rdent_regions" "all" {}

output "region_ids" {
  description = "Region IDs available from the endpoint."
  value       = data.k0rdent_regions.all.ids
}

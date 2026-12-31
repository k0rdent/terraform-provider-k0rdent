# One address, such as a control-plane VIP. A /32 has no gateway.
resource "k0rdent_subnet" "api_vip" {
  id      = "api-vip"
  network = k0rdent_network.training.id

  # Choose a pool in your region whose prefix length range includes /32.
  address_pool  = "/v1/regions/us-texas-1/networking/address-pools/vip"
  prefix_length = 32
}

output "api_vip" {
  description = "Single-host subnet CIDR reserved for the API virtual address."
  value       = k0rdent_subnet.api_vip.cidr
}

variable "host_ssh_public_key" {
  type        = string
  description = "Public SSH key for the demo user on the instance group's hosts. Set TF_VAR_host_ssh_public_key if any node pool uses a machine type with infrastructureProvider: nico."
  default     = null
}

# vm.sh writes vms; the others have defaults, overridden on the VM host by
# a local.auto.tfvars of its own in the state directory (docs/development.md).

variable "vms" {
  type        = set(string)
  description = "Names of the VMs to run, from local.matrix in main.tf."
  default     = []
}

variable "storage_pool" {
  type        = string
  description = "Incus storage pool for the VMs' disks."
  default     = "default"
}

variable "network_cidr" {
  type        = string
  description = "Address of the host on the VMs' bridge, with its prefix (NAT, IPv4 only)."
  default     = "10.231.66.1/24"
}

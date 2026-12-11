terraform {
  required_version = ">= 1.10"

  required_providers {
    incus = {
      source  = "lxc/incus"
      version = "~> 1.2"
    }
  }
}

# Always the Incus server of the machine that runs tofu, through its Unix
# socket (vm.sh runs tofu there, and vm.sh's incus commands use local:),
# whatever default remote the user's Incus client has.
provider "incus" {
  default_remote = "local"

  remote {
    name    = "local"
    address = "unix://"
  }
}

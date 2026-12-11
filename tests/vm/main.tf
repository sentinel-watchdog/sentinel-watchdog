# The VM matrix of task test-vm (D-085, D-093, D-111): one disposable VM per
# distribution (Rocky 8 has none: B-090), from the distribution's cloud image on images: with its own
# kernel. Run through vm.sh (task vm-up, task vm-down), never in place:
# state, keys and the public key stay outside the repository.

locals {
  project = "sentinel-vm"

  # family selects the packages and the commands that start the SSH server;
  # vm.sh uses the name's prefix for its own checks (SELinux, AppArmor).
  matrix = {
    debian12  = { image = "debian/12", family = "debian" }
    debian13  = { image = "debian/13", family = "debian" }
    ubuntu22  = { image = "ubuntu/22.04", family = "debian" }
    ubuntu24  = { image = "ubuntu/24.04", family = "debian" }
    ubuntu26  = { image = "ubuntu/26.04", family = "debian" }
    rocky9    = { image = "rockylinux/9", family = "rhel" }
    rocky10   = { image = "rockylinux/10", family = "rhel" } # needs an x86-64-v3 host CPU
    leap16    = { image = "opensuse/16.0", family = "suse" }
    alpine322 = { image = "alpine/3.22", family = "alpine" } # OpenRC, musl: no systemd
  }

  # The images have no SSH server; bootcmd runs before cloud-init makes
  # the host keys. agent_disk: the image wants the Incus agent from a disk
  # (requirements.cdrom_agent); secureboot: the image boots only without it
  # (requirements.secureboot); agent_module: sentinel_vm_agent.te, so the
  # agent keeps working once vm.sh turns SELinux on.
  families = {
    debian = {
      bootcmd      = []
      packages     = ["openssh-server", "sudo"]
      runcmd       = [["systemctl", "enable", "--now", "ssh"]]
      agent_disk   = false
      secureboot   = true
      agent_module = false
    }
    rhel = {
      # SELinux policy and fixfiles, so vm.sh can turn SELinux on, and
      # checkpolicy for the module that keeps the Incus agent working.
      bootcmd  = []
      packages = ["openssh-server", "sudo", "selinux-policy-targeted", "policycoreutils", "checkpolicy"]
      runcmd = [
        ["systemctl", "enable", "--now", "sshd"],
        ["sh", "-c", "cd /root && checkmodule -M -m -o sentinel_vm_agent.mod sentinel_vm_agent.te && semodule_package -o sentinel_vm_agent.pp -m sentinel_vm_agent.mod && semodule -i sentinel_vm_agent.pp"],
      ]
      agent_disk   = true
      secureboot   = true
      agent_module = true
    }
    suse = {
      bootcmd      = []
      packages     = ["openssh-server", "sudo"]
      runcmd       = [["systemctl", "enable", "--now", "sshd"]]
      agent_disk   = false
      secureboot   = true
      agent_module = false
    }
    alpine = {
      bootcmd      = [["apk", "add", "openssh-keygen"]]
      packages     = ["openssh", "openssh-sftp-server", "sudo"]
      runcmd       = [["rc-update", "add", "sshd", "default"], ["rc-service", "sshd", "restart"]]
      agent_disk   = false
      secureboot   = false
      agent_module = false
    }
  }

  selected = { for name, vm in local.matrix : name => merge(vm, local.families[vm.family]) if contains(var.vms, name) }
}

resource "incus_project" "matrix" {
  name        = local.project
  description = "Disposable VMs for Sentinel Watchdog's root integration tests"

  # Images come from the default project's cache; profiles are the
  # project's own (the VMs use none), so no device of the host's default
  # profile reaches them; networks belong to the default project.
  config = {
    "features.images"          = "false"
    "features.profiles"        = "true"
    "features.storage.volumes" = "true"
    "features.networks"        = "false"
  }

  lifecycle {
    precondition {
      condition     = alltrue([for name in var.vms : contains(keys(local.matrix), name)])
      error_message = "vms: unknown name; the matrix has ${join(", ", sort(keys(local.matrix)))}."
    }
  }
}

resource "incus_network" "bridge" {
  name = "sentinelvm0"
  type = "bridge"

  config = {
    "ipv4.address" = var.network_cidr
    "ipv4.nat"     = "true"
    "ipv4.dhcp"    = "true"
    "ipv6.address" = "none"
  }
}

resource "incus_instance" "vm" {
  for_each = local.selected

  project  = incus_project.matrix.name
  name     = each.key
  image    = "images:${each.value.image}/cloud"
  type     = "virtual-machine"
  profiles = []

  config = merge(
    {
      "limits.cpu"    = "2"
      "limits.memory" = "2GiB"
      "cloud-init.user-data" = templatefile("${path.module}/cloud-init.yaml.tftpl", {
        ssh_public_key = trimspace(file("${path.module}/test-vm.pub"))
        bootcmd        = each.value.bootcmd
        packages       = each.value.packages
        runcmd         = each.value.runcmd
        agent_module   = each.value.agent_module ? file("${path.module}/sentinel_vm_agent.te") : ""
      })
    },
    each.value.secureboot ? {} : { "security.secureboot" = "false" },
  )

  device {
    name = "root"
    type = "disk"
    properties = {
      path = "/"
      pool = var.storage_pool
      size = "20GiB"
    }
  }

  device {
    name = "eth0"
    type = "nic"
    properties = {
      network = incus_network.bridge.name
    }
  }

  dynamic "device" {
    for_each = each.value.agent_disk ? ["agent"] : []
    content {
      name = device.value
      type = "disk"
      properties = {
        source = "agent:config"
      }
    }
  }

  wait_for {
    type = "cloud-init"
  }
}

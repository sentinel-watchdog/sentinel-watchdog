#!/bin/sh
# Start or remove VMs of the matrix (main.tf) on this machine's Incus with
# OpenTofu (D-111). Run by tests/vm/client.sh (task vm-up, task vm-down),
# locally or over ssh, from a fresh copy of tests/vm plus test-vm.pub.
#
# Usage: vm.sh up <copy dir> <vm>...     add these VMs to the running set
#        vm.sh down <copy dir> [<vm>...] remove these VMs; none named: all,
#                                        with the project and the network
# The running set is the one in the OpenTofu state, which lives with an
# optional local.auto.tfvars (storage_pool, network_cidr) in
# $SENTINEL_VM_DIR/state, default ~/.cache/sentinel-watchdog/vm/state.
# Only the project sentinel-vm and the network sentinelvm0 are touched.
#
# Output: one line "vm <name> <IPv4> ssh-ed25519 <key>" per running VM,
# its host key read through the Incus agent; everything else on stderr.
# Exit status: 0 done, 1 a step failed, 2 usage.
set -eu
# Byte ranges in the patterns below ([a-z] must not match upper case).
LC_ALL=C
export LC_ALL

readonly PROJECT=sentinel-vm
readonly MODULE_FILES="versions.tf variables.tf main.tf .terraform.lock.hcl cloud-init.yaml.tftpl sentinel_vm_agent.te test-vm.pub"
# The longest any step may take: an agent, cloud-init, a relabel.
readonly WAIT_SECONDS=600

die() {
	echo "vm.sh: $*" >&2
	exit 1
}

usage() {
	echo "usage: vm.sh up <copy dir> <vm>... | vm.sh down <copy dir> [<vm>...]" >&2
	exit 2
}

# in_list <word> <list>: whether the space-separated list holds word.
in_list() {
	case " $2 " in *" $1 "*) return 0 ;; esac
	return 1
}

# vm_exec <vm> <command>...: run a command as root in the VM, for at most
# WAIT_SECONDS, so a stuck agent or guest cannot hold the state lock.
vm_exec() {
	exec_vm=$1
	shift
	timeout "$WAIT_SECONDS" incus exec "local:$exec_vm" --project "$PROJECT" -- "$@"
}

# wait_agent <vm>: wait until the Incus agent answers in the VM.
wait_agent() {
	waited=0
	until vm_exec "$1" true >/dev/null 2>&1; do
		if [ "$waited" -ge "$WAIT_SECONDS" ]; then
			case $1 in rocky10*) die "$1: no Incus agent after ${WAIT_SECONDS}s (Rocky 10 boots only on an x86-64-v3 CPU)" ;; esac
			die "$1: no Incus agent after ${WAIT_SECONDS}s"
		fi
		sleep 5
		waited=$((waited + 5))
	done
}

# booted <vm>: systemd in the VM has finished starting up.
booted() {
	case $(vm_exec "$1" systemctl is-system-running --wait 2>/dev/null) in
		running | degraded) return 0 ;;
	esac
	return 1
}

# selinux_on <vm>: SELinux enforcing on a Rocky VM. The images ship it
# disabled; going from disabled to enforcing needs one permissive boot
# that relabels the files (Red Hat's procedure), then enforcing.
selinux_on() {
	[ "$(vm_exec "$1" getenforce)" = Enforcing ] && return 0
	# Without it, the agent stops answering once SELinux is on.
	vm_exec "$1" semodule -l | grep -qx sentinel_vm_agent || die "$1: SELinux module sentinel_vm_agent not installed"
	echo "$1: turning SELinux on (relabel and reboot)" >&2
	# Some images boot with selinux=0; grubby is absent on others.
	vm_exec "$1" sh -c 'command -v grubby >/dev/null && grubby --update-kernel ALL --remove-args selinux || true'
	vm_exec "$1" sed -i 's/^SELINUX=.*/SELINUX=permissive/' /etc/selinux/config
	vm_exec "$1" fixfiles -F onboot >/dev/null
	incus restart "local:$1" --project "$PROJECT" >&2
	wait_agent "$1"
	# The relabel boot reboots once more by itself and never finishes
	# starting up: wait for a boot that does, permissive and relabelled.
	waited=0
	until booted "$1" && [ "$(vm_exec "$1" getenforce 2>/dev/null)" = Permissive ] && vm_exec "$1" sh -c '[ ! -e /.autorelabel ]'; do
		[ "$waited" -lt "$WAIT_SECONDS" ] || die "$1: relabel not finished after ${WAIT_SECONDS}s"
		sleep 5
		waited=$((waited + 5))
	done
	vm_exec "$1" sed -i 's/^SELINUX=.*/SELINUX=enforcing/' /etc/selinux/config
	vm_exec "$1" setenforce 1
	[ "$(vm_exec "$1" getenforce)" = Enforcing ] || die "$1: SELinux is not enforcing"
}

# shstk_booted <vm>: the VM's kernel booted with clearcpuid=user_shstk.
shstk_booted() {
	vm_exec "$1" grep -Eq '(^| )clearcpuid=user_shstk( |$)' /proc/cmdline
}

# shstk_off <vm>: a Rocky 10 VM boots without user shadow stack (B-091).
# On an AMD host with kernel 7.0, every process of a Rocky 10 VM faulted
# at once on shadow-stack accesses, with the same pointer, within minutes
# to hours of boot, though none uses a shadow stack; with
# clearcpuid=user_shstk the guest kernel does not support user shadow
# stack, and the VMs ran without a fault. The image boots from a fixed
# grub.cfg on the EFI partition (no boot loader entries grubby could
# change), so the argument goes on each of its kernel lines that lacks it,
# synced before the restart. check_vm calls it after selinux_on: a reboot
# before the relabel freezes systemd on SELinux denials.
shstk_off() {
	shstk_booted "$1" && return 0
	echo "$1: user shadow stack off (reboot)" >&2
	# shellcheck disable=SC2016 # expanded by the shell in the VM
	vm_exec "$1" sh -c 'set -e; for f in /boot/efi/EFI/*/grub.cfg; do grep -q "^[[:space:]]*linux[a-z]*[[:space:]]" "$f"; sed -i "/clearcpuid=user_shstk/!s/^\([[:space:]]*linux[a-z]*[[:space:]].*\)$/\1 clearcpuid=user_shstk/" "$f"; done; sync' \
		|| die "$1: cannot add clearcpuid=user_shstk to grub.cfg"
	incus restart "local:$1" --project "$PROJECT" >&2
	wait_agent "$1"
	shstk_booted "$1" || die "$1: clearcpuid=user_shstk not on the kernel command line"
}

# check_vm <vm>: a new VM is ready for task test-vm and task test-package.
check_vm() {
	wait_agent "$1"
	vm_exec "$1" cloud-init status --wait >/dev/null || die "$1: cloud-init failed"
	case $1 in
		rocky10*)
			selinux_on "$1"
			shstk_off "$1"
			;;
		rocky*) selinux_on "$1" ;;
		debian* | ubuntu*)
			[ "$(vm_exec "$1" cat /sys/module/apparmor/parameters/enabled | head -c 16)" = Y ] || die "$1: AppArmor is not enabled"
			;;
	esac
	echo "$1: kernel $(vm_exec "$1" uname -r | head -c 128), image $(incus config get "local:$1" volatile.base_image --project "$PROJECT" | cut -c1-12)" >&2
}

# record <vm>: the VM's line of output, with its address now, after any
# reboot, and its host key read through the agent; status 1, with the
# reason on stderr, when it has neither.
record() {
	addr=$(incus list local: --project "$PROJECT" -f csv -c n4 | sed -n "s/^$1,\"\{0,1\}\([0-9.]*\) .*/\1/p" | head -n 1)
	if [ -z "$addr" ]; then
		echo "vm.sh: $1: no IPv4 address" >&2
		return 1
	fi
	# Root in the VM chooses this text: cut on this side, then one key in base64, printed with
	# printf, since echo may expand escapes in it into another record.
	# A read that fails leaves a "!" after what it printed: a cut key is not a key.
	key=$({ vm_exec "$1" cat /etc/ssh/ssh_host_ed25519_key.pub || printf '!'; } | head -c 1024)
	key=$(printf '%s\n' "$key" | sed -n '1s/^ssh-ed25519 \([A-Za-z0-9+/=]\{1,\}\)\( .*\)\{0,1\}$/\1/p')
	case $key in
		?*) ;;
		*)
			echo "vm.sh: $1: no ed25519 SSH host key" >&2
			return 1
			;;
	esac
	printf 'vm %s %s ssh-ed25519 %s\n' "$1" "$addr" "$key"
}

main() {
	[ $# -ge 2 ] || usage
	cmd=$1
	src=$2
	shift 2
	case $cmd in
		up) [ $# -ge 1 ] || usage ;;
		down) ;;
		*) usage ;;
	esac
	for name in "$@"; do
		case $name in '' | *[!a-z0-9]*) usage ;; esac
	done
	for tool in incus tofu flock timeout; do
		command -v "$tool" >/dev/null || die "$tool not found"
	done

	state=${SENTINEL_VM_DIR:-$HOME/.cache/sentinel-watchdog/vm}/state
	mkdir -p "$state"
	chmod 700 "$state"
	exec 9>"$state/lock"
	flock -w "$WAIT_SECONDS" 9 || die "another vm.sh holds $state/lock"

	# OpenTofu applies every configuration file in the directory: drop
	# those of an older definition. Settings (*.tfvars) and state stay.
	rm -f -- "$state"/*.tf "$state"/*.tf.json "$state"/*.tofu "$state"/*.tofu.json
	for f in $MODULE_FILES; do
		[ -f "$src/$f" ] || die "missing $f in $src"
		cp "$src/$f" "$state/$f"
	done
	tofu -chdir="$state" init -input=false -lockfile=readonly >&2

	if [ "$cmd" = down ] && [ $# -eq 0 ]; then
		tofu -chdir="$state" destroy -auto-approve -input=false >&2
		rm -f "$state/terraform.tfvars"
		return 0
	fi

	# The running set is what the state holds, also after an apply that
	# failed halfway: up adds the names given, down removes them.
	old=""
	if [ -f "$state/terraform.tfstate" ]; then
		list=$(tofu -chdir="$state" state list) || die "cannot read the OpenTofu state"
		old=$(echo "$list" | sed -n 's/^incus_instance\.vm\["\([a-z0-9]*\)"\]$/\1/p')
	fi
	set_new=""
	for name in $old; do
		[ "$cmd" = down ] && in_list "$name" "$*" && continue
		set_new="$set_new $name"
	done
	if [ "$cmd" = up ]; then
		for name in "$@"; do
			in_list "$name" "$set_new" || set_new="$set_new $name"
		done
	fi
	tfvars=""
	for name in $set_new; do
		tfvars="$tfvars\"$name\", "
	done
	printf 'vms = [%s]\n' "${tfvars%, }" >"$state/terraform.tfvars"
	tofu -chdir="$state" apply -auto-approve -input=false >&2

	# Only new or requested VMs are checked; the others are left alone.
	if [ "$cmd" = up ]; then
		for name in "$@"; do
			check_vm "$name"
		done
	fi
	# A VM asked for must answer. Another one that does not (it crashed,
	# B-091) is left out of the ssh_config, not a reason to fail.
	for name in $set_new; do
		record "$name" && continue
		if [ "$cmd" = up ] && in_list "$name" "$*"; then
			exit 1
		fi
		echo "vm.sh: $name: left out of the ssh_config" >&2
	done
}

main "$@"

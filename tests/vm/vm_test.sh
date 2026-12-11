#!/bin/sh
# Table test of tests/vm/vm.sh (D-111) with tofu, incus, flock and timeout
# replaced by stubs that record what they are asked: up adds VMs, down
# removes the ones named and leaves the others alone, only down without
# names destroys, and the running set comes from the OpenTofu state, also
# after an apply that failed halfway. No Incus, OpenTofu or VM needed.
#
# Usage: tests/vm/vm_test.sh <repo dir>
# Exit status: 0 all cases pass, 1 a case failed.
set -eu
VM_SH="$(cd "$1" && pwd)/tests/vm/vm.sh"
readonly VM_SH
failures=0
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

fail() {
	echo "FAIL $*" >&2
	failures=$((failures + 1))
}

# Stubs. tofu: "state list" prints $tmp/state_list, apply and destroy log
# the vms they were given; incus: exec answers like a ready VM and logs
# the command, list prints $tmp/addresses.
mkdir "$tmp/bin" "$tmp/src"
cat >"$tmp/bin/tofu" <<EOF
#!/bin/sh
dir=\${1#-chdir=}
shift
case \$1 in
	init) ;;
	state) cat "$tmp/state_list" ;;
	apply) echo "apply \$(cat "\$dir/terraform.tfvars")" >>"$tmp/log" ;;
	destroy) echo destroy >>"$tmp/log" ;;
esac
EOF
cat >"$tmp/bin/incus" <<EOF
#!/bin/sh
case \$1 in
	exec)
		vm=\${2#local:}
		shift 5
		echo "exec \$vm \$*" >>"$tmp/log"
		case "\$*" in
			getenforce) echo Enforcing ;;
			"cat /sys/module/apparmor/parameters/enabled") echo Y ;;
			"cat /etc/ssh/ssh_host_ed25519_key.pub") echo "ssh-ed25519 KEY\$vm root@\$vm" ;;
			"semodule -l") echo sentinel_vm_agent ;;
		esac
		;;
	list) cat "$tmp/addresses" ;;
	restart) echo "restart \$2" >>"$tmp/log" ;;
	config) echo abcdef0123456789 ;;
esac
EOF
printf '#!/bin/sh\nexit 0\n' >"$tmp/bin/flock"
printf '#!/bin/sh\nshift\nexec "$@"\n' >"$tmp/bin/timeout"
chmod +x "$tmp/bin"/*
for f in versions.tf variables.tf main.tf .terraform.lock.hcl cloud-init.yaml.tftpl sentinel_vm_agent.te test-vm.pub; do
	: >"$tmp/src/$f"
done
cat >"$tmp/addresses" <<'EOF'
alpine322,"10.0.0.9 (eth0)"
debian13,"10.0.0.13 (enp5s0)"
rocky9,"10.0.0.19 (eth0)"
EOF

# run <state list> <vm.sh arguments>...: run vm.sh with the state holding
# these instances ("" for no state file) and the files named in $LEFTOVER
# left by an older definition; output in $tmp/out, status in $status.
run() {
	rm -rf "$tmp/vmdir" "$tmp/log"
	mkdir -p "$tmp/vmdir/state"
	for f in ${LEFTOVER:-}; do
		: >"$tmp/vmdir/state/$f"
	done
	: >"$tmp/log"
	: >"$tmp/state_list"
	if [ -n "$1" ]; then
		: >"$tmp/vmdir/state/terraform.tfstate"
		for vm in $1; do
			printf 'incus_instance.vm["%s"]\n' "$vm" >>"$tmp/state_list"
		done
		printf 'incus_network.bridge\nincus_project.matrix\n' >>"$tmp/state_list"
	fi
	shift
	status=0
	PATH="$tmp/bin:$PATH" SENTINEL_VM_DIR="$tmp/vmdir" sh "$VM_SH" "$@" >"$tmp/out" 2>"$tmp/err" || status=$?
}

# expect <name> <grep pattern on the log> [! for absent]
expect() {
	if [ "${3:-}" = "!" ]; then
		if grep -q -- "$2" "$tmp/log"; then fail "$1: '$2' in the log"; else echo "ok   $1"; fi
	elif grep -q -- "$2" "$tmp/log"; then
		echo "ok   $1"
	else
		fail "$1: no '$2' in the log"
	fi
}

run "" up "$tmp/src" debian13 rocky9
expect "up on an empty state" 'apply vms = \["debian13", "rocky9"\]'
expect "up checks the new VMs" 'exec rocky9 cloud-init status --wait'
if [ "$(cat "$tmp/out")" = "vm debian13 10.0.0.13 ssh-ed25519 KEYdebian13
vm rocky9 10.0.0.19 ssh-ed25519 KEYrocky9" ]; then echo "ok   up prints one record per VM"; else fail "up output: $(cat "$tmp/out")"; fi

run "debian13 rocky9" up "$tmp/src" alpine322
expect "up adds to the running set" 'apply vms = \["debian13", "rocky9", "alpine322"\]'
expect "up checks only the VM it adds" 'exec debian13 cloud-init' '!'

run "alpine322 debian13 rocky9" down "$tmp/src" rocky9
expect "down removes the VM named" 'apply vms = \["alpine322", "debian13"\]'
expect "down destroys nothing else" 'destroy' '!'
expect "down checks no survivor" 'cloud-init' '!'
expect "down restarts nothing" 'restart' '!'

run "debian13" down "$tmp/src" debian13
expect "down of the last VM keeps the project" 'apply vms = \[\]'
expect "down of the last VM destroys nothing" 'destroy' '!'

run "debian13 rocky9" down "$tmp/src"
expect "down without names destroys all" 'destroy'
expect "down without names applies nothing" 'apply' '!'

# A first up that failed after creating debian13: the state holds it, no
# other list does. Removing another VM must keep it.
run "debian13" down "$tmp/src" rocky9
expect "after a failed up, down of another VM keeps the created one" 'apply vms = \["debian13"\]'
expect "after a failed up, down of another VM destroys nothing" 'destroy' '!'

# A file of an older definition (or one added by hand) would still be
# part of the module OpenTofu applies; the settings file stays.
LEFTOVER="outputs.tf extra.tf.json extra.tofu local.auto.tfvars" run "debian13" up "$tmp/src" debian13
for f in outputs.tf extra.tf.json extra.tofu; do
	if [ -e "$tmp/vmdir/state/$f" ]; then fail "leftover $f kept"; else echo "ok   leftover $f removed"; fi
done
if [ -e "$tmp/vmdir/state/local.auto.tfvars" ]; then echo "ok   local.auto.tfvars kept"; else fail "local.auto.tfvars removed"; fi

# A VM already running that no longer answers (it crashed, B-091) is left
# out, not a reason to fail a command about other VMs: ubuntu24 has no
# address in the stubbed list.
run "debian13 ubuntu24" down "$tmp/src" rocky9
if [ "$status" -eq 0 ] && [ "$(cat "$tmp/out")" = "vm debian13 10.0.0.13 ssh-ed25519 KEYdebian13" ] && grep -q 'ubuntu24' "$tmp/err"; then
	echo "ok   down leaves out a survivor that does not answer"
else
	fail "broken survivor on down: status $status, out $(cat "$tmp/out")"
fi
run "ubuntu24" up "$tmp/src" debian13
if [ "$status" -eq 0 ] && [ "$(cat "$tmp/out")" = "vm debian13 10.0.0.13 ssh-ed25519 KEYdebian13" ]; then
	echo "ok   up leaves out a survivor that does not answer"
else
	fail "broken survivor on up: status $status, out $(cat "$tmp/out")"
fi

run "" up "$tmp/src" ubuntu24
if [ "$status" -eq 1 ] && grep -q 'ubuntu24: no IPv4 address' "$tmp/err"; then echo "ok   no address fails"; else fail "no address: status $status"; fi

run "" up "$tmp/src" "debian13;id"
if [ "$status" -eq 2 ] && [ ! -s "$tmp/log" ]; then echo "ok   bad name refused before any command"; else fail "bad name: status $status"; fi

[ "$failures" -eq 0 ] || exit 1

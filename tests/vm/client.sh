#!/bin/sh
# Client side of the VM matrix (D-111), run by task vm-up and task vm-down
# from the repository root. It copies the definition in tests/vm and a
# throwaway public key to the machine with Incus (this one, or VM_HOST over
# ssh), runs vm.sh there, and writes an ssh_config and a known_hosts for
# the VMs it reports.
#
# Usage: VMS="<vm>..." client.sh up    add these VMs to the running set
#        VMS="<vm>..." client.sh down  remove these VMs; VMS empty: all
#        client.sh write-config <dir> <key> <vm host or ""> [<vm>...] < records
#          (the last step alone, for tests/vm/client_test.sh)
# Environment: VMS, VM names separated by spaces (from the environment, so
#   no shell ever parses them); VM_HOST, an ssh host name with Incus and
#   OpenTofu (empty: this machine); SENTINEL_VM_DIR, where the key and the
#   files for each VM host live (default ~/.cache/sentinel-watchdog/vm),
#   outside the repository: <dir>/id_ed25519, <dir>/hosts/<host>/ssh_config.
# Exit status: 0 done, 1 a step failed, 2 usage or refused input.
set -eu
# Byte ranges in the patterns below ([a-z] must not match upper case).
LC_ALL=C
export LC_ALL

# The files vm.sh needs, nothing else from the working tree.
readonly STAGE_FILES="versions.tf variables.tf main.tf .terraform.lock.hcl cloud-init.yaml.tftpl sentinel_vm_agent.te vm.sh"

refuse() {
	echo "vm: $*" >&2
	exit 2
}

die() {
	echo "vm: $*" >&2
	exit 1
}

# valid_ipv4 <address>: four decimal numbers from 0 to 255.
valid_ipv4() {
	case $1 in *[!0-9.]* | .* | *. | *..*) return 1 ;; esac
	old_ifs=$IFS
	IFS=.
	# shellcheck disable=SC2086 # split on dots on purpose
	set -- $1
	IFS=$old_ifs
	[ $# -eq 4 ] || return 1
	for octet in "$@"; do
		case $octet in ????*) return 1 ;; esac
		[ "$octet" -le 255 ] || return 1
	done
}

# write_config <dir> <key> <vm host or ""> [<vm>...]: read "vm <name>
# <IPv4> ssh-ed25519 <key>" records on stdin, as printed by vm.sh on a host
# that may be compromised, and replace <dir>/ssh_config and
# <dir>/known_hosts. Any other line, or a VM named after the host that has
# no record, refuses the whole output and leaves the files as they were:
# an ssh_config line from the host, such as ProxyCommand, would run a
# command here, and a missing Host block would send ssh to a real host of
# that name.
write_config() {
	wc_dir=$1 wc_key=$2 wc_host=$3
	shift 3
	# The loop below reuses the positional parameters for each record.
	wc_want=$*
	wc_cfg=$(mktemp "$wc_dir/ssh_config.XXXXXX")
	wc_known=$(mktemp "$wc_dir/known_hosts.XXXXXX")
	seen=" "
	while IFS= read -r line || [ -n "$line" ]; do
		case $line in *[!A-Za-z0-9.+/=\ -]*) bad_record "$line" ;; esac
		set -f
		# shellcheck disable=SC2086 # fields of a checked record
		set -- $line
		set +f
		[ $# -eq 5 ] && [ "$1" = vm ] && [ "$4" = ssh-ed25519 ] || bad_record "$line"
		case $2 in '' | *[!a-z0-9]*) bad_record "$line" ;; esac
		case $5 in '' | *[!A-Za-z0-9+/=]*) bad_record "$line" ;; esac
		valid_ipv4 "$3" || bad_record "$line"
		case $seen in *" $2 "* | *" $3 "*) bad_record "$line" ;; esac
		seen="$seen$2 $3 "
		{
			echo "Host $2"
			echo "	HostName $3"
			echo "	User vmtest"
			echo "	IdentityFile $wc_key"
			echo "	IdentitiesOnly yes"
			echo "	UserKnownHostsFile $wc_dir/known_hosts"
			echo "	StrictHostKeyChecking yes"
			echo "	HostKeyAlias $2" # a key vouches for one VM, not for an address
			[ -z "$wc_host" ] || echo "	ProxyCommand ssh -W %h:%p $wc_host"
		} >>"$wc_cfg"
		echo "$2 ssh-ed25519 $5" >>"$wc_known"
	done
	for want in $wc_want; do
		case $seen in *" $want "*) ;; *) bad_record "no record for $want" ;; esac
	done
	chmod 644 "$wc_cfg" "$wc_known"
	mv "$wc_known" "$wc_dir/known_hosts"
	mv "$wc_cfg" "$wc_dir/ssh_config"
}

bad_record() {
	rm -f "$wc_cfg" "$wc_known"
	die "unexpected output from vm.sh, nothing written: $1"
}

main() {
	[ $# -ge 1 ] || refuse "usage: VMS=\"<vm>...\" client.sh up|down"
	cmd=$1
	if [ "$cmd" = write-config ]; then
		shift
		[ $# -ge 3 ] || refuse "usage: client.sh write-config <dir> <key> <vm host or \"\"> [<vm>...]"
		write_config "$@"
		return
	fi
	[ $# -eq 1 ] || refuse "VM names go in VMS, not in arguments"
	set -f
	# shellcheck disable=SC2086 # VMS is a list of names, split as data
	set -- ${VMS:-}
	set +f
	case $cmd in
		up) [ $# -ge 1 ] || refuse "up: name the VMs, for example VMS=\"debian13 rocky9\"" ;;
		down) ;;
		*) refuse "unknown command $cmd" ;;
	esac
	for name in "$@"; do
		case $name in *[!a-z0-9]*) refuse "VMS: $name is not a VM name" ;; esac
	done
	host=${VM_HOST:-}
	case $host in -* | .* | *[!A-Za-z0-9._-]*) refuse "VM_HOST must be an ssh host name" ;; esac
	base=${SENTINEL_VM_DIR:-$HOME/.cache/sentinel-watchdog/vm}
	case $base in /*) ;; *) refuse "SENTINEL_VM_DIR must be an absolute path" ;; esac
	case $base in *[!A-Za-z0-9._/-]* | */../* | */..) refuse "SENTINEL_VM_DIR must be a plain path" ;; esac
	repo=$(cd "$(git rev-parse --show-toplevel)" && pwd -P)
	case "$base/" in "$repo/"*) refuse "SENTINEL_VM_DIR must be outside the repository" ;; esac
	mkdir -p "$base"
	# Again on the real path: a link outside the repository may lead inside,
	# and the private key must never land in the working tree.
	base=$(cd "$base" && pwd -P)
	case "$base/" in "$repo/"*) refuse "SENTINEL_VM_DIR must be outside the repository" ;; esac
	case $base in *[!A-Za-z0-9._/-]*) refuse "SENTINEL_VM_DIR must be a plain path" ;; esac
	dir=$base/hosts/${host:-local}

	mkdir -p "$dir"
	chmod 700 "$base" "$base/hosts" "$dir"
	[ -f "$base/id_ed25519" ] || ssh-keygen -q -t ed25519 -N '' -C sentinel-vm -f "$base/id_ed25519"

	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT
	mkdir "$tmp/stage"
	for f in $STAGE_FILES; do
		[ -f "tests/vm/$f" ] && [ ! -L "tests/vm/$f" ] || die "tests/vm/$f is missing or not a regular file"
		cp "tests/vm/$f" "$tmp/stage/$f"
	done
	cp "$base/id_ed25519.pub" "$tmp/stage/test-vm.pub"
	# shellcheck disable=SC2086 # a fixed list of plain names, split on purpose
	(cd "$tmp/stage" && COPYFILE_DISABLE=1 tar --no-xattrs -cf - -- $STAGE_FILES test-vm.pub) >"$tmp/stage.tar"

	# The names are checked above, so they can be part of the command line.
	remote="set -eu; t=\$(mktemp -d); trap 'rm -rf \"\$t\"' EXIT; tar -xf - -C \"\$t\"; chmod 700 \"\$t\"; sh \"\$t/vm.sh\" $cmd \"\$t\" $*"
	if [ -n "$host" ]; then
		echo "vm: $cmd on $host" >&2
		# The host may be compromised: a reply over 64 KiB (128 blocks of 512
		# bytes) ends ssh with an error instead of filling the disk.
		(
			ulimit -f 128
			ssh -- "$host" "$remote" <"$tmp/stage.tar" >"$tmp/records"
		)
	else
		echo "vm: $cmd on this machine" >&2
		SENTINEL_VM_DIR=$base sh -c "$remote" <"$tmp/stage.tar" >"$tmp/records"
	fi
	if [ "$cmd" = up ]; then
		write_config "$dir" "$base/id_ed25519" "$host" "$@" <"$tmp/records"
	else
		write_config "$dir" "$base/id_ed25519" "$host" <"$tmp/records"
		return 0
	fi

	for name in "$@"; do
		ssh -F "$dir/ssh_config" -o BatchMode=yes -- "$name" 'sudo -n true' </dev/null || die "$name: no ssh login with sudo"
		scp -q -F "$dir/ssh_config" -o BatchMode=yes "$tmp/stage/test-vm.pub" "$name:/tmp/sentinel-vm-check" || die "$name: scp failed"
		ssh -F "$dir/ssh_config" -o BatchMode=yes -- "$name" 'rm -f /tmp/sentinel-vm-check' </dev/null
	done
	echo "vm: ready; for example task test-vm HOST=$1 SSH_CONFIG=$dir/ssh_config" >&2
}

main "$@"

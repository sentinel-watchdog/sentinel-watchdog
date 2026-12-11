#!/bin/sh
# Table test of tests/vm/client.sh (D-111): the records a VM host prints
# become an ssh_config and a known_hosts, and any other line, or a missing
# requested VM, refuses the whole output; bad VMS, VM_HOST and
# SENTINEL_VM_DIR are refused before ssh, ssh-keygen or tar run.
# Hand-written records, no VM needed.
#
# Usage: tests/vm/client_test.sh <repo dir>
# Exit status: 0 all cases pass, 1 a case failed.
set -eu
CLIENT="$(cd "$1" && pwd)/tests/vm/client.sh"
readonly CLIENT
failures=0
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

fail() {
	echo "FAIL $*" >&2
	failures=$((failures + 1))
}

readonly KEY_A=AAAAC3NzaC1lZDI1NTE5AAAAIGxhYmVsLWEtZm9yLXRoZS10ZXN0LW9ubHktYWFh
readonly KEY_B=AAAAC3NzaC1lZDI1NTE5AAAAIGxhYmVsLWItZm9yLXRoZS10ZXN0LW9ubHktYmJi

# same <file> <want file> <name>
same() {
	if cmp -s "$1" "$2"; then
		echo "ok   $3"
	else
		fail "$3 differs"
	fi
}

# Two good records, through a jump host, both requested: the expected files.
mkdir "$tmp/good"
printf 'vm debian13 10.231.66.20 ssh-ed25519 %s\nvm rocky9 10.231.66.21 ssh-ed25519 %s\n' "$KEY_A" "$KEY_B" \
	| sh "$CLIENT" write-config "$tmp/good" /k/id_ed25519 vmhost debian13 rocky9 || fail "good records refused"
cat >"$tmp/want_config" <<EOF
Host debian13
	HostName 10.231.66.20
	User vmtest
	IdentityFile /k/id_ed25519
	IdentitiesOnly yes
	UserKnownHostsFile $tmp/good/known_hosts
	StrictHostKeyChecking yes
	ProxyCommand ssh -W %h:%p vmhost
Host rocky9
	HostName 10.231.66.21
	User vmtest
	IdentityFile /k/id_ed25519
	IdentitiesOnly yes
	UserKnownHostsFile $tmp/good/known_hosts
	StrictHostKeyChecking yes
	ProxyCommand ssh -W %h:%p vmhost
EOF
printf '10.231.66.20 ssh-ed25519 %s\n10.231.66.21 ssh-ed25519 %s\n' "$KEY_A" "$KEY_B" >"$tmp/want_known"
same "$tmp/good/ssh_config" "$tmp/want_config" ssh_config
same "$tmp/good/known_hosts" "$tmp/want_known" known_hosts

# A last record without a newline is read, not dropped.
mkdir "$tmp/nonl"
printf 'vm debian13 10.231.66.20 ssh-ed25519 %s' "$KEY_A" \
	| sh "$CLIENT" write-config "$tmp/nonl" /k/id "" debian13 2>/dev/null || fail "last record without newline refused"
if grep -q '^Host debian13$' "$tmp/nonl/ssh_config" 2>/dev/null; then
	echo "ok   last record without newline"
else
	fail "last record without newline dropped"
fi

# Boundary addresses are valid.
mkdir "$tmp/edge"
printf 'vm a 0.0.0.0 ssh-ed25519 %s\nvm b 255.255.255.255 ssh-ed25519 %s\n' "$KEY_A" "$KEY_B" \
	| sh "$CLIENT" write-config "$tmp/edge" /k/id "" || fail "boundary addresses refused"

# Without a jump host: no ProxyCommand. No record (all VMs removed): empty files.
mkdir "$tmp/local"
printf 'vm alpine322 10.0.0.2 ssh-ed25519 %s\n' "$KEY_A" \
	| sh "$CLIENT" write-config "$tmp/local" /k/id "" || fail "local record refused"
if grep -q ProxyCommand "$tmp/local/ssh_config"; then
	fail "local: ProxyCommand written"
else
	echo "ok   local without ProxyCommand"
fi
sh "$CLIENT" write-config "$tmp/local" /k/id "" </dev/null || fail "no record refused"
if [ -s "$tmp/local/ssh_config" ] || [ -s "$tmp/local/known_hosts" ]; then
	fail "no record: files not empty"
else
	echo "ok   no record, empty files"
fi

# refused <name> <record> [<required vm>...]: the output is refused, the
# previous files stay and no temporary file is left.
refused() {
	name=$1 records=$2
	shift 2
	dir=$tmp/bad
	rm -rf "$dir"
	mkdir "$dir"
	echo previous >"$dir/ssh_config"
	echo previous >"$dir/known_hosts"
	if printf '%s' "$records" | sh "$CLIENT" write-config "$dir" /k/id vmhost "$@" 2>/dev/null; then
		fail "$name: accepted"
	elif [ "$(cat "$dir/ssh_config")" != previous ] || [ "$(cat "$dir/known_hosts")" != previous ]; then
		fail "$name: files changed"
	elif [ "$(find "$dir" -type f | wc -l)" -ne 2 ]; then
		fail "$name: temporary files left"
	else
		echo "ok   refused: $name"
	fi
}

refused "ssh_config directive" "	ProxyCommand touch /tmp/pwned"
refused "directive after a record" "vm debian13 10.0.0.2 ssh-ed25519 $KEY_A
ProxyCommand sh"
refused "blank line" "vm debian13 10.0.0.2 ssh-ed25519 $KEY_A

"
refused "extra field" "vm debian13 10.0.0.2 ssh-ed25519 $KEY_A extra"
refused "tab separator" "vm	debian13 10.0.0.2 ssh-ed25519 $KEY_A"
refused "shell characters" "vm debian13 10.0.0.2 ssh-ed25519 \$(id)"
refused "name with dash option" "vm -oProxyCommand=x 10.0.0.2 ssh-ed25519 $KEY_A"
refused "upper-case name" "vm Debian13 10.0.0.2 ssh-ed25519 $KEY_A"
refused "octet over 255" "vm debian13 10.0.0.256 ssh-ed25519 $KEY_A"
refused "four-digit octet" "vm debian13 10.0.0.0255 ssh-ed25519 $KEY_A"
refused "three octets" "vm debian13 10.0.2 ssh-ed25519 $KEY_A"
refused "empty octet" "vm debian13 10..0.2 ssh-ed25519 $KEY_A"
refused "leading dot" "vm debian13 .10.0.0.2 ssh-ed25519 $KEY_A"
refused "trailing dot" "vm debian13 10.0.0.2. ssh-ed25519 $KEY_A"
refused "host name for address" "vm debian13 evil.example ssh-ed25519 $KEY_A"
refused "other key type" "vm debian13 10.0.0.2 ssh-rsa $KEY_A"
refused "key with a comment" "vm debian13 10.0.0.2 ssh-ed25519 $KEY_A root@x"
refused "key outside base64" "vm debian13 10.0.0.2 ssh-ed25519 AAAA-x"
refused "duplicate name" "vm debian13 10.0.0.2 ssh-ed25519 $KEY_A
vm debian13 10.0.0.3 ssh-ed25519 $KEY_B"
refused "other first word" "Host debian13 10.0.0.2 ssh-ed25519 $KEY_A"
refused "requested VM missing" "vm debian13 10.0.0.2 ssh-ed25519 $KEY_A" debian13 rocky9
refused "empty reply for a requested VM" "" debian13

# Input checks, in a throwaway repository, with ssh, ssh-keygen and tar
# replaced by stubs that leave a mark: nothing may run.
mkdir "$tmp/bin" "$tmp/repo"
git -C "$tmp/repo" init -q
for tool in ssh ssh-keygen tar; do
	printf '#!/bin/sh\ntouch "%s/ran-%s"\n' "$tmp" "$tool" >"$tmp/bin/$tool"
	chmod +x "$tmp/bin/$tool"
done

# rejected <name> <env assignments> <command>: exit 2 and no stub ran.
rejected() {
	name=$1 assignments=$2 command=$3
	rm -f "$tmp"/ran-*
	status=0
	# shellcheck disable=SC2086 # the assignments are split on purpose
	(cd "$tmp/repo" && env PATH="$tmp/bin:$PATH" $assignments sh "$CLIENT" "$command") >/dev/null 2>&1 || status=$?
	if [ "$status" -ne 2 ]; then
		fail "$name: exit $status, want 2"
	elif ls "$tmp"/ran-* >/dev/null 2>&1; then
		fail "$name: a command ran"
	else
		echo "ok   rejected: $name"
	fi
}

out=$tmp/vmdir
rejected "no VM for up" "SENTINEL_VM_DIR=$out" up
rejected "VMS with a semicolon" "SENTINEL_VM_DIR=$out VMS=debian13;id" up
rejected "VMS with a glob" "SENTINEL_VM_DIR=$out VMS=deb*" up
rejected "VMS with a path" "SENTINEL_VM_DIR=$out VMS=../x" down
rejected "VM_HOST option" "SENTINEL_VM_DIR=$out VMS=debian13 VM_HOST=-oProxyCommand=x" up
rejected "VM_HOST with user" "SENTINEL_VM_DIR=$out VMS=debian13 VM_HOST=root@h" up
rejected "VM_HOST dot" "SENTINEL_VM_DIR=$out VMS=debian13 VM_HOST=." up
rejected "VM_HOST dot-dot" "SENTINEL_VM_DIR=$out VMS=debian13 VM_HOST=.." up
rejected "relative SENTINEL_VM_DIR" "SENTINEL_VM_DIR=vmdir VMS=debian13" up
rejected "SENTINEL_VM_DIR with dot-dot" "SENTINEL_VM_DIR=$out/../x VMS=debian13" up
rejected "SENTINEL_VM_DIR in the repository" "SENTINEL_VM_DIR=$tmp/repo/vmstate VMS=debian13" up
mkdir "$tmp/repo/inside"
ln -s "$tmp/repo/inside" "$tmp/link"
rejected "SENTINEL_VM_DIR linked into the repository" "SENTINEL_VM_DIR=$tmp/link VMS=debian13" up
if [ -n "$(ls -A "$tmp/repo/inside")" ]; then
	fail "linked SENTINEL_VM_DIR: files written in the repository"
fi
rejected "unknown command" "SENTINEL_VM_DIR=$out VMS=debian13" destroy

# The tasks: what the command line says reaches client.sh, even when the
# shell already exports VMS or VM_HOST (Task lets an exported variable win
# over its own env:). An empty exported VMS would turn a named vm-down into
# "remove all". The real Taskfile, with client.sh replaced by a stub.
mkdir -p "$tmp/tasks/tests/vm" "$tmp/tasks/packaging"
cp "$1/Taskfile.yml" "$tmp/tasks/"
printf 'echo v0.0.0\n' >"$tmp/tasks/packaging/pkg-version.sh"
# shellcheck disable=SC2016 # the stub expands them, not this script
printf '#!/bin/sh\necho "$1 [$VMS] [$VM_HOST]"\n' >"$tmp/tasks/tests/vm/client.sh"
for t in vm-up vm-down; do
	got=$(cd "$tmp/tasks" && VMS='' VM_HOST=other task --silent "$t" VMS="rocky9 debian13" VM_HOST=right 2>&1) || true
	if [ "$got" = "${t#vm-} [rocky9 debian13] [right]" ]; then
		echo "ok   $t passes the names and host given"
	else
		fail "$t with VMS and VM_HOST exported: $got"
	fi
done

[ "$failures" -eq 0 ] || exit 1

#!/bin/sh
# Test of the tasks that pass command-line variables to a script: what the
# command line says must reach the script even when the shell already
# exports a variable of the same name. Task lets an exported variable win
# over its own env:, so an exported empty VMS would turn a named vm-down
# into "remove all", and an exported HOST would send test-vm or
# test-package (root, destructive) to another machine. The real Taskfile,
# with the scripts or ssh replaced by stubs; nothing leaves this machine.
#
# Usage: tests/tasks/env_test.sh <repo dir>
# Exit status: 0 all cases pass, 1 a case failed.
set -eu
REPO=$(cd "$1" && pwd)
readonly REPO
failures=0
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

fail() {
	echo "FAIL $*" >&2
	failures=$((failures + 1))
}

mkdir -p "$tmp/tasks/tests/vm" "$tmp/tasks/packaging" "$tmp/bin"
cp "$REPO/Taskfile.yml" "$tmp/tasks/"
printf 'echo v0.0.0\n' >"$tmp/tasks/packaging/pkg-version.sh"
# shellcheck disable=SC2016 # the stubs expand them, not this script
printf '#!/bin/sh\necho "$1 [$VMS] [$VM_HOST]"\n' >"$tmp/tasks/tests/vm/client.sh"
# The ssh stub logs its environment's HOST and SSH_CONFIG, then one
# argument per line, and fails, so the task stops at its first ssh call.
# shellcheck disable=SC2016
printf '#!/bin/sh\n{ echo "env HOST=${HOST-unset} SSH_CONFIG=${SSH_CONFIG-unset}"; printf "%%s\\n" "$@"; } >>"%s/ssh.log"\nexit 1\n' "$tmp" >"$tmp/bin/ssh"
chmod +x "$tmp/bin/ssh"

# The env-precedence experiment of Task would make env: win and hide a
# regression; the tests run Task's default behaviour.
TASK_X_ENV_PRECEDENCE=0
export TASK_X_ENV_PRECEDENCE

for t in vm-up vm-down; do
	got=$(cd "$tmp/tasks" && VMS='' VM_HOST=other task --silent "$t" VMS="rocky9 debian13" VM_HOST=right 2>&1) || true
	if [ "$got" = "${t#vm-} [rocky9 debian13] [right]" ]; then
		echo "ok   $t passes the names and host given"
	else
		fail "$t with VMS and VM_HOST exported: $got"
	fi
done

# ssh_first <task> <want> <environment and arguments>...: run the task
# with the stub ssh; the stub's log up to the first "uname" must be <want>
# (lines joined by "|"), or empty for "no ssh call".
ssh_first() {
	st_name=$1 st_want=$2
	shift 2
	rm -f "$tmp/ssh.log"
	(cd "$tmp/tasks" && env -u HOST -u SSH_CONFIG PATH="$tmp/bin:$PATH" SENTINEL_DISPOSABLE_HOST=1 "$@" >/dev/null 2>&1) || true
	st_got=$(sed '/^uname$/q' "$tmp/ssh.log" 2>/dev/null | tr '\n' '|')
	if [ "$st_got" = "$st_want" ]; then
		echo "ok   $st_name"
	else
		fail "$st_name: ssh log '$st_got', want '$st_want'"
	fi
}

# FROM is required by test-upgrade only; the other tasks ignore it.
for t in test-vm test-package test-upgrade; do
	ssh_first "$t uses the host and ssh_config given" \
		"env HOST=right SSH_CONFIG=/right|-F|/right|--|right|uname|" \
		HOST=other SSH_CONFIG=/other task --silent "$t" HOST=right SSH_CONFIG=/right FROM=v0.0.1
	ssh_first "$t without SSH_CONFIG passes no -F" \
		"env HOST=right SSH_CONFIG=|--|right|uname|" \
		task --silent "$t" HOST=right FROM=v0.0.1
	ssh_first "$t with an empty SSH_CONFIG given passes no -F" \
		"env HOST=right SSH_CONFIG=|--|right|uname|" \
		SSH_CONFIG=/other task --silent "$t" HOST=right SSH_CONFIG= FROM=v0.0.1
	ssh_first "$t refuses an empty HOST before ssh" "" \
		HOST=other task --silent "$t" HOST= FROM=v0.0.1
	ssh_first "$t refuses an SSH_CONFIG with a space before ssh" "" \
		task --silent "$t" HOST=right "SSH_CONFIG=/a b" FROM=v0.0.1
	ssh_first "$t refuses a HOST with shell syntax before ssh" "" \
		task --silent "$t" "HOST=right;touch $tmp/ran" FROM=v0.0.1
	if [ -e "$tmp/ran" ]; then
		fail "$t: a shell parsed HOST"
		rm -f "$tmp/ran"
	fi
done

ssh_first "test-upgrade refuses a FROM that is not a release tag before ssh" "" \
	task --silent test-upgrade HOST=right "FROM=v1;touch $tmp/ran"
if [ -e "$tmp/ran" ]; then
	fail "test-upgrade: a shell parsed FROM"
	rm -f "$tmp/ran"
fi
ssh_first "test-upgrade refuses a FROM of several lines before ssh" "" \
	task --silent test-upgrade HOST=right "FROM=v0.0.1
v0.0.2"
# The last assignment wins in env: the variable is empty for this run.
ssh_first "test-upgrade refuses without SENTINEL_DISPOSABLE_HOST before ssh" "" \
	SENTINEL_DISPOSABLE_HOST= task --silent test-upgrade HOST=right FROM=v0.0.1

[ "$failures" -eq 0 ] || exit 1

#!/bin/sh
# Upgrade from a published release to a new package on a real host, with
# the state a running installation has (3e-6, AC9): a process service, a
# job, audit records written by the old version. It checks that the upgrade
# restarts sentineld as the new version and keeps the configuration, the
# audit chain and the services. POSIX sh like lifecycle.sh; deb with apt-get
# or rpm with dnf, and systemd: the hosts a release is rehearsed on.
#
# It installs packages and changes /etc: run it only as root on a disposable
# VM (task test-upgrade). It refuses otherwise.
#
# Usage: SENTINEL_DISPOSABLE_HOST=1 upgrade.sh <released package> <new package> <new version>
#   <new version> is what the new sentineld reports (`sentineld -version`).
# Exit status: 0 every check passed, 1 a check failed, 2 refused or usage.
set -eu
PATH=/usr/sbin:/usr/bin:/sbin:/bin
export PATH

refuse() {
	echo "upgrade: $*" >&2
	exit 2
}
[ "${SENTINEL_DISPOSABLE_HOST:-}" = 1 ] || refuse "changes the host; run it on a disposable VM (task test-upgrade)"
[ "$(id -u)" = 0 ] || refuse "must run as root"
if [ $# -ne 3 ] || [ ! -f "$1" ] || [ ! -f "$2" ] || [ -z "$3" ]; then
	echo "usage: upgrade.sh <released package> <new package> <new version>" >&2
	exit 2
fi
OLD=$(cd "$(dirname "$1")" && pwd)/$(basename "$1")
NEW=$(cd "$(dirname "$2")" && pwd)/$(basename "$2")
readonly OLD NEW EXPECT="$3" CONFIG=/etc/sentinel/sentinel.yaml SOCKET=/run/sentinel/sentinel.sock
readonly WORKER=upgrade-worker JOB=upgrade-job
if [ -e /var/lib/sentinel ] || [ -L /var/lib/sentinel ] || [ -e /etc/sentinel ] || [ -L /etc/sentinel ]; then
	refuse "/etc/sentinel or /var/lib/sentinel exists: not a fresh disposable host"
fi
[ -d /run/systemd/system ] || refuse "unsupported: needs systemd"
case $OLD:$NEW in
	*.deb:*.deb) format=deb tool=apt-get ;;
	*.rpm:*.rpm) format=rpm tool=dnf ;;
	*) refuse "unsupported: two .deb or two .rpm packages" ;;
esac
command -v "$tool" >/dev/null 2>&1 || refuse "unsupported: $format without $tool"
TMP=$(mktemp -d)
readonly TMP
trap 'rm -rf "$TMP"' EXIT
failures=0
step=setup

say() { echo "---- $*"; }
fail() {
	echo "FAIL [$step] $*" >&2
	failures=$((failures + 1))
}
check() { # check <description> <command...>: a failure is counted
	desc=$1
	shift
	if "$@" >/dev/null 2>&1; then echo "ok   [$step] $desc"; else fail "$desc"; fi
}
# must <description> <command...>: a step the rest depends on; on failure
# it prints the command's output and stops, so the VM is not changed further.
must() {
	desc=$1
	shift
	if "$@" >"$TMP/out" 2>&1; then
		echo "ok   [$step] $desc"
		return 0
	fi
	cat "$TMP/out" >&2
	echo "FAIL [$step] $desc: stopping" >&2
	exit 1
}
wait_for() { # wait_for <seconds> <command...>: polls until the command succeeds
	limit=$1
	shift
	i=0
	while [ "$i" -lt "$((limit * 4))" ]; do
		"$@" >/dev/null 2>&1 && return 0
		sleep 0.25
		i=$((i + 1))
	done
	return 1
}

# The commands docs/operations.md documents, as in lifecycle.sh.
install_pkg() {
	case $format in
		deb) DEBIAN_FRONTEND=noninteractive apt-get install -y -o Dpkg::Options::=--force-confold "$1" ;;
		rpm) dnf install -y "$1" ;;
	esac
}
pkg_version() {
	case $format in
		deb) dpkg-deb -f "$1" Version ;;
		rpm) rpm -qp --nosignature --qf '%{VERSION}-%{RELEASE}' "$1" ;;
	esac
}
older() { # older <a> <b>: a sorts before b for this package manager
	case $format in
		deb) dpkg --compare-versions "$1" lt "$2" ;;
		rpm) [ "$(rpm --eval "%{lua: print(rpm.vercmp('$1', '$2'))}")" = -1 ] ;;
	esac
}
started() { # active and answering on its socket
	wait_for 20 systemctl is-active -q sentineld.service && wait_for 20 test -S "$SOCKET"
}
# sentinelctl -json output is indented with tabs, one member per line.
# json_field <name>: the first string value of that member; num_field: the
# first number.
json_field() { sed -n "s/^[[:space:]]*\"$1\": \"\\([^\"]*\\)\".*/\\1/p" | head -n 1; }
num_field() { sed -n "s/^[[:space:]]*\"$1\": \\([0-9][0-9]*\\).*/\\1/p" | head -n 1; }
status_field() { sentinelctl status -json | json_field "$1"; }
integrity() { sentinelctl status -json | json_field integrity; }
audit_seq() { sentinelctl status -json | num_field seq; }
daemon_pid() { systemctl show -p MainPID --value sentineld.service; }
worker_pid() { sentinelctl supervisor status "$WORKER" -json | num_field pid; }
# running <pid getter>: a process is running.
running() { [ "$("$1")" -gt 0 ] 2>/dev/null; }
# replaced <pid getter> <old pid>: a process is running, another one.
replaced() {
	now=$("$1")
	[ "${now:-0}" -gt 0 ] 2>/dev/null && [ "$now" != "$2" ]
}
# restart_outcome <seq>: the hash of the first record after <seq> that is
# the successful outcome of `supervisor restart` on the worker. Members of
# a record come in a fixed order, "hash" after "action", "target" and
# "result"; the job's own records in between are skipped.
restart_outcome() {
	sentinelctl audit -n 100 -json | awk -v after="$1" -v target="\"$WORKER\"" '
		{ line = $0; sub(/^[[:space:]]+/, "", line) }
		line ~ /^"seq": [0-9]/ { n = line; gsub(/[^0-9]/, "", n); seq = n + 0; a = ""; t = ""; r = ""; next }
		line ~ /^"action": / { a = line }
		line ~ /^"target": / { t = line }
		line ~ /^"result": / { r = line }
		line ~ /^"hash": / && seq > after + 0 && a ~ /"supervisor\.restart"/ && index(t, target) && r ~ /"ok"/ {
			h = line; sub(/^"hash": "/, "", h); sub(/".*/, "", h); print h; exit
		}'
}
restarted_after() { [ -n "$(restart_outcome "$1")" ]; }
audit_has() { sentinelctl audit -n 1000 -json | grep -qF "\"hash\": \"$1\""; }
# binary_is <version>: the installed sentineld says exactly that version
# ("sentineld <version> (commit ..., built ...)").
binary_is() { [ "$(/usr/bin/sentineld -version | awk '{ print $2 }')" = "$1" ]; }
positive() { [ "${1:-0}" -gt 0 ] 2>/dev/null; }
config_sum() { cat "$CONFIG" /etc/sentinel/supervisor/upgrade.yaml | cksum; }

# A running installation: the supervisor with a process service and a job,
# both valid for the released version and the new one.
write_config() {
	cat >>"$CONFIG" <<-EOF || return 1
		# upgrade: local edit
		modules:
		  supervisor:
		    enabled: true
		    processes: true
	EOF
	mkdir -p /etc/sentinel/supervisor || return 1
	cat >/etc/sentinel/supervisor/upgrade.yaml <<-EOF
		version: 1
		services:
		  - name: $WORKER
		    command: /bin/sleep
		    args: ["31337"]
		jobs:
		  - name: $JOB
		    schedule: "* * * * *"
		    command: /bin/true
	EOF
}

say "$format: $(basename "$OLD") -> $(basename "$NEW"), expecting $EXPECT"
step=versions
must "released $(pkg_version "$OLD") sorts before new $(pkg_version "$NEW")" older "$(pkg_version "$OLD")" "$(pkg_version "$NEW")"

step="released version"
must "install the released package" install_pkg "$OLD"
must "configure a process service and a job" write_config
must "enable" systemctl enable sentineld.service
must "start" systemctl start sentineld.service
must "started" started
must "worker running" wait_for 20 running worker_pid
check "job listed" sentinelctl supervisor status "$JOB"
# An audited operate command: its outcome is the record the new version
# must still read.
seq=$(audit_seq)
must "audit sequence read ($seq)" positive "$seq"
must "restart the worker (audited)" sentinelctl supervisor restart "$WORKER"
must "the restart's outcome is in the audit log" wait_for 10 restarted_after "$seq"
hash=$(restart_outcome "$seq")
must "worker running again" wait_for 20 running worker_pid
version=$(status_field version)
pid=$(daemon_pid)
worker=$(worker_pid)
sum=$(config_sum)
must "sentineld reports a version" test -n "$version"
must "sentineld $version has a pid ($pid)" positive "$pid"
must "the worker has a pid ($worker)" positive "$worker"
check "audit integrity ok before" test "$(integrity)" = ok

step=upgrade
must "upgrade to the new package" install_pkg "$NEW"
check "active after the upgrade" started
check "sentineld restarted (pid $pid)" wait_for 20 replaced daemon_pid "$pid"
check "runs the new version $EXPECT (was $version)" test "$(status_field version)" = "$EXPECT"
check "the installed binary is $EXPECT" binary_is "$EXPECT"
check "configuration unchanged" test "$(config_sum)" = "$sum"
check "audit integrity ok after" test "$(integrity)" = ok
check "the released version's restart outcome is still read ($hash)" audit_has "$hash"
check "worker restarted (pid $worker)" wait_for 20 replaced worker_pid "$worker"
check "job still listed" sentinelctl supervisor status "$JOB"
seq=$(audit_seq)
must "audit sequence read ($seq)" positive "$seq"
check "restart the worker under the new version" sentinelctl supervisor restart "$WORKER"
check "its outcome extends the chain" wait_for 10 restarted_after "$seq"
check "audit integrity ok after the new record" test "$(integrity)" = ok
check "still enabled" systemctl is-enabled -q sentineld.service

if [ "$failures" -gt 0 ]; then
	say "upgrade: $failures checks failed"
	exit 1
fi
say "upgrade: ok"

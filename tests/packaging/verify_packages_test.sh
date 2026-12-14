#!/usr/bin/env bash
# Test of the checks in verify_packages.sh that refuse executable package
# metadata beyond the scripts D-102 binds (F12): RPM scriptlets other than
# the four, RPM triggers and file triggers, DEB control members other than
# the usual ones. Builds tiny packages with rpmbuild and dpkg-deb from the
# repository's scripts, one change each, and runs the checker on a dist
# directory holding only that package. The packages are not whole (only the
# configuration file), so the checker always fails; each case looks for its own line.
#
# Runs in the image of tests/packaging/Dockerfile (task test-package-verify).
# Usage: verify_packages_test.sh <repo dir>
# Exit status: 0 all cases pass, 1 a case failed.
set -euo pipefail

[[ $# -eq 1 ]] || {
	echo "usage: verify_packages_test.sh <repo dir>" >&2
	exit 2
}
REPO=$(cd "$1" && pwd)
readonly REPO SCRIPTS=$REPO/packaging/scripts
work=$(mktemp -d)
trap 'rm -rf "${work:?}"' EXIT
failures=0

# The four scriptlets of D-102, each the repository's script.
readonly FOUR="%pre -f $SCRIPTS/preinstall.sh
%post -f $SCRIPTS/rpm/post
%preun -f $SCRIPTS/rpm/preun
%postun -f $SCRIPTS/rpm/postun"

# rpm_pkg <spec lines> [scriptlets]: builds an RPM with the scriptlets (FOUR
# by default) plus the given lines; prints its path.
rpm_pkg() {
	local top scriptlets=${2-$FOUR}
	top=$(mktemp -d "$work/rpm.XXXXXX")
	cat >"$top/test.spec" <<SPEC
Name: sentinel-watchdog
Version: 0.3.1
Release: 1
Summary: test fixture
License: MIT
BuildArch: noarch
%description
test fixture
$scriptlets
$1
%install
mkdir -p %{buildroot}/etc/sentinel
cp $REPO/packaging/sentinel.yaml %{buildroot}/etc/sentinel/sentinel.yaml
%files
/etc/sentinel/sentinel.yaml
SPEC
	rpmbuild -bb --quiet --define "_topdir $top" "$top/test.spec" >"$top/log" 2>&1 || {
		cat "$top/log" >&2
		return 1
	}
	echo "$top"/RPMS/noarch/*.rpm
}

# deb_pkg <extra control member> <its content>: builds a DEB with the four
# maintainer scripts and conffiles, plus the given member unless empty;
# prints its path.
deb_pkg() {
	local root
	root=$(mktemp -d "$work/deb.XXXXXX")/pkg
	mkdir -p "$root/DEBIAN" "$root/etc/sentinel"
	cp "$REPO/packaging/sentinel.yaml" "$root/etc/sentinel/sentinel.yaml"
	cat >"$root/DEBIAN/control" <<CONTROL
Package: sentinel-watchdog
Version: 0.3.1
Architecture: amd64
Maintainer: test <test@example.invalid>
Description: test fixture
CONTROL
	echo /etc/sentinel/sentinel.yaml >"$root/DEBIAN/conffiles"
	install -m 0755 "$SCRIPTS/preinstall.sh" "$root/DEBIAN/preinst"
	install -m 0755 "$SCRIPTS/deb/postinst" "$root/DEBIAN/postinst"
	install -m 0755 "$SCRIPTS/deb/prerm" "$root/DEBIAN/prerm"
	install -m 0755 "$SCRIPTS/deb/postrm" "$root/DEBIAN/postrm"
	[[ -z $1 ]] || {
		printf '%s\n' "$2" >"$root/DEBIAN/$1"
		chmod 0755 "$root/DEBIAN/$1"
	}
	dpkg-deb --root-owner-group -b "$root" "${root%/pkg}/p.deb" >/dev/null
	echo "${root%/pkg}/p.deb"
}

# verify <package> <name in dist>: the checker's output for a dist holding
# only that package.
verify() {
	local dist
	dist=$(mktemp -d "$work/dist.XXXXXX")
	cp "$1" "$dist/$2"
	SENTINEL_PKG_VERSION=0.3.1 SOURCE_DATE_EPOCH=0 \
		bash "$REPO/tests/packaging/verify_packages.sh" "$REPO" "$dist" >"$work/out" 2>&1 || true
}

# The lines this test is about: none for a package without extras.
readonly METADATA='scriptlets are not|is not packaging/scripts|interpreter|triggers:|unexpected control member'

# expect <case> <package> <name in dist> <text, or "" for none of METADATA>
# [text that must be absent]: the checker must also have examined the
# package (a line names it) and reached its summary line, so that an
# accepted case shows the checks ran.
expect() {
	verify "$2" "$3"
	if ! grep -qF -e "$3: " "$work/out" || ! grep -q '^package-verify: ' "$work/out"; then
		echo "FAIL $1: the checker did not examine the package to the end" >&2
		cat "$work/out" >&2
		failures=$((failures + 1))
		return
	fi
	if [[ -n ${5:-} ]] && grep -qF -e "$5" "$work/out"; then
		echo "FAIL $1: a line '$5'" >&2
		failures=$((failures + 1))
		return
	fi
	if [[ -z $4 ]]; then
		if grep -Eq -e "$METADATA" "$work/out"; then
			echo "FAIL $1: refused for its scripts" >&2
			grep -E -e "$METADATA" "$work/out" >&2
			failures=$((failures + 1))
			return
		fi
	elif ! grep -qF -e "$4" "$work/out"; then
		echo "FAIL $1: no line '$4'" >&2
		cat "$work/out" >&2
		failures=$((failures + 1))
		return
	fi
	echo "ok   $1"
}

readonly RPM=sentinel-watchdog-0.3.1-1.x86_64.rpm DEB=sentinel-watchdog_0.3.1_amd64.deb

expect "rpm with the four scriptlets" "$(rpm_pkg "")" "$RPM" ""
expect "rpm with %pretrans" "$(rpm_pkg $'%pretrans\necho extra')" "$RPM" \
	"+pretrans scriptlet (using /bin/sh):"
expect "rpm with a %posttrans program and no body" "$(rpm_pkg '%posttrans -p /bin/true')" "$RPM" \
	"+posttrans program: /bin/true"
expect "rpm with %verifyscript" "$(rpm_pkg $'%verifyscript\necho extra')" "$RPM" \
	"+verify scriptlet (using /bin/sh):"
expect "rpm with a trigger" "$(rpm_pkg $'%triggerin -- bash\necho extra')" "$RPM" \
	"$RPM: triggers:"
expect "rpm with a file trigger" "$(rpm_pkg $'%filetriggerin -- /usr/lib\necho extra')" "$RPM" \
	"$RPM: file triggers:"
# A %post that carries the text of %preun and %postun, both missing: the
# listing of every scriptlet reads the same, so each one is compared on its
# own too (review RD1).
{
	cat "$SCRIPTS/rpm/post"
	printf '\npreuninstall scriptlet (using /bin/sh):\n'
	cat "$SCRIPTS/rpm/preun"
	printf '\npostuninstall scriptlet (using /bin/sh):\n'
	cat "$SCRIPTS/rpm/postun"
} >"$work/merged-post"
expect "rpm with %preun and %postun hidden in %post" \
	"$(rpm_pkg "" "%pre -f $SCRIPTS/preinstall.sh
%post -f $work/merged-post")" "$RPM" "$RPM: PREUN is not packaging/scripts/rpm/preun" \
	"$RPM: scriptlets are not the four"
expect "deb with the usual control members" "$(deb_pkg "" "")" "$DEB" ""
expect "deb with a config script" "$(deb_pkg config $'#!/bin/sh\necho extra')" "$DEB" \
	"$DEB: unexpected control member config"
expect "deb with triggers" "$(deb_pkg triggers 'interest /usr/lib')" "$DEB" \
	"$DEB: unexpected control member triggers"

[[ $failures -eq 0 ]] && echo "verify_packages_test: ok"
[[ $failures -eq 0 ]]

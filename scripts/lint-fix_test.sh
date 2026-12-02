#!/bin/bash
#
# Drive scripts/lint-fix.sh, the pre-commit hook's lint step, against the
# stand-in golangci-lint, docker and lsof in scripts/testdata/lint-fix: no real
# lint run and no Docker daemon. Each case stages a Go file in a scratch
# repository, runs the script, and checks the lint calls it made and what it
# printed.
#
# Usage: scripts/lint-fix_test.sh

set -euo pipefail

scripts="$(cd "$(dirname "$0")" && pwd)"
standin="$scripts/testdata/lint-fix"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/fake" "$work/home" "$work/repo/scripts"
export FAKE_DIR="$work/fake"
# A trailing slash, as macOS sets TMPDIR: the lock path must still be right.
export TMPDIR="$work/"

cp "$scripts/lint-fix.sh" "$work/repo/scripts/lint-fix.sh"
cd "$work/repo"
git init -q .
mkdir -p pkg/x && printf 'package x\n' >pkg/x/x.go
git add pkg/x/x.go

notice="Waiting for another golangci-lint run to finish (pids holding or waiting on the lock: 4242 4343); Ctrl-C aborts the commit..."

failures=0
case_failed=0
fail() {
	echo "    $1" >&2
	case_failed=1
}
# run NAME PATH LOCK_PIDS: run the script with that PATH, with LOCK_PIDS (one
# per line, or empty) holding or waiting on the golangci-lint lock.
run() {
	current="$1"
	case_failed=0
	: >"$FAKE_DIR/calls"
	rm -f "$FAKE_DIR/lock-pids"
	if [ -n "$3" ]; then
		printf '%s\n' "$3" >"$FAKE_DIR/lock-pids"
	fi
	local got=0
	env -u GOPATH -u GOBIN HOME="$work/home" PATH="$2" bash scripts/lint-fix.sh >"$work/out" 2>&1 || got=$?
	if [ "$got" -ne 0 ]; then
		fail "exit $got, want 0"
		sed 's/^/    /' "$work/out" >&2
	fi
}
# called LINE / printed COUNT LINE: whether a lint call was exactly LINE, and
# how many times the script printed LINE.
called() { grep -Fxq -- "$1" "$FAKE_DIR/calls" || fail "no call: $1"; }
printed() {
	local n
	n=$(grep -Fxc -- "$2" "$work/out" || true)
	[ "$n" -eq "$1" ] || fail "printed $n times, want $1: $2"
}
report() {
	if [ "$case_failed" -ne 0 ]; then
		echo "FAIL $current" >&2
		failures=$((failures + 1))
	else
		echo "ok   $current"
	fi
}

local_path="$standin/lint:$standin/tools:/usr/bin:/bin"
docker_path="$standin/tools:/usr/bin:/bin"

run "a local run waits for the lock and names who holds it" "$local_path" "$(printf '4242\n4343')"
called "golangci-lint run --fix --allow-serial-runners --timeout=5m ./pkg/x/..."
called "golangci-lint run --allow-serial-runners --timeout=5m ./pkg/x/..."
printed 2 "$notice"
report

run "a local run with the lock free prints no notice" "$local_path" ""
called "golangci-lint run --allow-serial-runners --timeout=5m ./pkg/x/..."
printed 0 "$notice"
report

run "a Docker run takes no flag and prints no notice" "$docker_path" "$(printf '4242\n4343')"
called "docker run --rm -v $work/repo:/app -w /app golangci/golangci-lint:latest golangci-lint run --fix --timeout=5m ./pkg/x/..."
called "docker run --rm -v $work/repo:/app -w /app golangci/golangci-lint:latest golangci-lint run --timeout=5m ./pkg/x/..."
printed 0 "$notice"
report

exit "$failures"

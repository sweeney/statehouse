#!/usr/bin/env bash
# Fixture tests for cleanup-recent-log.sh. Runs locally with no sudo:
#   ./deploy/test-cleanup-recent-log.sh
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
script="$here/cleanup-recent-log.sh"
pass=0
fail=0

ok() {
	echo "  ok   $1"
	pass=$((pass + 1))
}
bad() {
	echo "  FAIL $1"
	fail=$((fail + 1))
}
# expect DESC CMD...: ok if CMD succeeds, else FAIL.
expect() {
	local desc="$1"
	shift
	if "$@"; then ok "$desc"; else bad "$desc"; fi
}
# same CONTENT FILE: the file's content is exactly CONTENT.
same() { [[ "$(cat "$2")" == "$1" ]]; }
has() { grep -q "$1" "$2"; }
in_block() { awk '/^recent_log:/{f=1;next} f&&/^[^[:space:]]/{f=0} f' "$1" | grep -q max_size_mb; }
lines_of() { wc -l <"$1" | tr -d ' '; }

# fixture DIR LINES: a config with a recent_log block (and an unrelated
# max_size_mb elsewhere, which must survive), and a log of LINES lines.
fixture() {
	local dir="$1" n="$2"
	mkdir -p "$dir"
	cat >"$dir/config.yaml" <<EOF
site:
  id: home
recent_log:
  path: $dir/events.jsonl
  retention_hours: 72
  max_size_mb: 256
influx:
  enabled: true
  # not the recent log's key, and not in its block:
other:
  max_size_mb: 9
EOF
	: >"$dir/events.jsonl"
	local i
	for ((i = 0; i < n; i++)); do
		echo '{"ts":"2026-12-06T13:00:00Z","kind":"canonical","payload":{}}' >>"$dir/events.jsonl"
	done
}

run() { # run DIR ARGS...: the script against the fixture, no sudo
	local dir="$1"
	shift
	CONFIG="$dir/config.yaml" SUDO="" STATEHOUSE_BIN="$dir/none" "$script" "$@"
}

root="$(mktemp -d)"
trap 'rm -rf "$root"' EXIT

echo "an unshrunk log (over 8192 lines): --check exits 1, a real run refuses"
d="$root/big"
fixture "$d" 9000
before="$(cat "$d/config.yaml")"
if run "$d" --check >"$d/out" 2>&1; then bad "--check exited 0"; else ok "--check exits non-zero"; fi
expect "says why" has 'still over 8192 lines' "$d/out"
if run "$d" --yes >"$d/out" 2>&1; then bad "real run went ahead"; else ok "real run refuses"; fi
expect "config untouched" same "$before" "$d/config.yaml"

echo "a shrunk log with the key and a leftover tmp: --check changes nothing"
d="$root/small"
fixture "$d" 4096
touch "$d/events.jsonl.tmp"
before="$(cat "$d/config.yaml")"
expect "--check exits 0" run "$d" --check >"$d/out" 2>&1
expect "config untouched" same "$before" "$d/config.yaml"
expect "tmp untouched" test -e "$d/events.jsonl.tmp"
expect "reports the key" has 'max_size_mb in config: true' "$d/out"

echo "a real run with --yes: key and tmp gone, backup kept, the rest intact"
if run "$d" --yes >"$d/out" 2>&1; then ok "exits 0"; else
	bad "exits 0"
	cat "$d/out"
fi
if in_block "$d/config.yaml"; then bad "max_size_mb removed from recent_log"; else ok "max_size_mb removed from recent_log"; fi
expect "other block's key kept" has 'max_size_mb: 9' "$d/config.yaml"
expect "retention kept" has 'retention_hours: 72' "$d/config.yaml"
expect "influx kept" has 'enabled: true' "$d/config.yaml"
expect "tmp removed" test ! -e "$d/events.jsonl.tmp"
expect "backup written" compgen -G "$d/config.yaml.bak-*"
expect "backup is the original" same "$before" "$(compgen -G "$d/config.yaml.bak-*")"
expect "log untouched" test "$(lines_of "$d/events.jsonl")" = 4096

echo "re-run: nothing left to do"
after="$(cat "$d/config.yaml")"
expect "exits 0" run "$d" --yes >"$d/out" 2>&1
expect "reports key gone" has 'already gone' "$d/out"
expect "reports no tmp" has 'no leftover tmp' "$d/out"
expect "config unchanged" same "$after" "$d/config.yaml"
expect "no second backup" test "$(find "$d" -name 'config.yaml.bak-*' | wc -l | tr -d ' ')" = 1

echo "declining the prompt changes nothing"
d="$root/declined"
fixture "$d" 10
before="$(cat "$d/config.yaml")"
if printf 'n\nn\n' | run "$d" >"$d/out" 2>&1; then ok "exits 0"; else bad "exits 0"; fi
expect "config untouched" same "$before" "$d/config.yaml"

echo "sudo that fails is reported as sudo, not as a missing config"
d="$root/nosudo"
fixture "$d" 10
fake="$root/fake-sudo"
printf '#!/bin/sh\nexit 1\n' >"$fake"
chmod +x "$fake"
if CONFIG="$d/config.yaml" SUDO="$fake" "$script" --check >"$d/out" 2>&1; then bad "exits non-zero"; else ok "exits non-zero"; fi
expect "says sudo failed" has 'sudo failed' "$d/out"
if has 'config not found' "$d/out"; then bad "no misleading config error"; else ok "no misleading config error"; fi

echo "a missing config is an error"
if CONFIG="$root/nope.yaml" SUDO="" "$script" --check >/dev/null 2>&1; then bad "exited 0"; else ok "exits non-zero"; fi

echo "an unknown option is an error"
if run "$d" --bogus >/dev/null 2>&1; then bad "exited 0"; else ok "exits non-zero"; fi

echo
echo "$pass passed, $fail failed"
((fail == 0))

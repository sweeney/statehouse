#!/usr/bin/env bash
#
# Tidy up after #108/#110 on the statehouse host: the recent log now keeps
# only the newest 4096 events, so
#   - remove the ignored `max_size_mb` key from the recent_log block of the
#     config (statehouse warns about it at every start),
#   - remove a leftover `<log>.tmp` from an interrupted rotation,
#   - confirm the log has been shrunk (the new build does that on its first
#     start; this script never truncates or deletes the log itself).
#
# Usage (on the host, as a user with sudo):
#   ./cleanup-recent-log.sh --check     # report only; changes nothing
#   ./cleanup-recent-log.sh             # asks before each change
#   ./cleanup-recent-log.sh --yes       # no prompts
#
# Safe to re-run: each step is skipped when already done. The config is
# backed up (config.yaml.bak-<timestamp>) before it is edited. The edit only
# takes effect at the next statehouse restart (the warning is logged at
# start); this script does not restart it.
#
# For tests: CONFIG, SUDO and STATEHOUSE_BIN override the defaults.
set -euo pipefail

CONFIG="${CONFIG:-/etc/statehouse/config.yaml}"
SUDO="${SUDO-sudo}"
STATEHOUSE_BIN="${STATEHOUSE_BIN:-/opt/statehouse/bin/statehouse}"
MAX_LINES=8192 # the new log never holds more than 2 x 4096 lines

CHECK=false
YES=false
for arg in "$@"; do
	case "$arg" in
	--check | --dry-run) CHECK=true ;;
	--yes | -y) YES=true ;;
	-h | --help)
		sed -n '2,21p' "$0" | sed 's/^# \{0,1\}//'
		exit 0
		;;
	*)
		echo "unknown option: $arg (try --help)" >&2
		exit 2
		;;
	esac
done

die() {
	echo "ERROR: $*" >&2
	exit 1
}
info() { echo "==> $*"; }

confirm() {
	$YES && return 0
	local reply
	read -r -p "$1 [y/N] " reply
	[[ "$reply" == [yY] || "$reply" == [yY][eE][sS] ]]
}

# --- preconditions ----------------------------------------------------------
# sudo first: without it every check below fails, and would be misreported
# (a missing config, say). It needs a terminal to ask for a password.
if [[ -n "$SUDO" ]] && ! $SUDO -v; then
	die "sudo failed. Run this in a terminal (ssh -t ...), not through a non-interactive shell, so sudo can ask for the password."
fi
$SUDO test -f "$CONFIG" || die "config not found: $CONFIG"

# The recent_log block: from `recent_log:` to the next top-level key.
block="$($SUDO awk '/^recent_log:/{f=1;print;next} f&&/^[^[:space:]#]/{f=0} f' "$CONFIG")"
[[ -n "$block" ]] || die "no recent_log block in $CONFIG"
log_path="$(awk '/^[[:space:]]+path:/{print $2; exit}' <<<"$block")"
log_path="${log_path:-/var/lib/statehouse/events.jsonl}"
has_key=false
grep -Eq '^[[:space:]]+max_size_mb:' <<<"$block" && has_key=true

info "config:   $CONFIG"
info "log:      $log_path"

# The running build must be the one that keeps the window (#110), or the
# log will grow back and the key still mean something.
if [[ -e "$STATEHOUSE_BIN" ]]; then
	info "binary:   $(readlink "$STATEHOUSE_BIN" 2>/dev/null || echo "$STATEHOUSE_BIN")"
fi

# --- report -----------------------------------------------------------------
if $SUDO test -f "$log_path"; then
	size="$($SUDO wc -c "$log_path" | awk '{print $1}')"
	lines="$($SUDO wc -l "$log_path" | awk '{print $1}')"
	info "log size: $size bytes, $lines lines"
	if ((lines > MAX_LINES)); then
		echo "    the log is still over $MAX_LINES lines: the new build shrinks it at its first"
		echo "    start, so statehouse is not on #110 yet, or has not restarted since."
		log_ok=false
	else
		log_ok=true
	fi
else
	info "log size: (no file)"
	log_ok=true
fi
tmp="$log_path.tmp"
has_tmp=false
$SUDO test -e "$tmp" && has_tmp=true
info "max_size_mb in config: $has_key"
info "leftover $tmp: $has_tmp"

if $CHECK; then
	info "check only: nothing changed"
	$log_ok || exit 1
	exit 0
fi

# --- changes ----------------------------------------------------------------
$log_ok || die "the log has not been shrunk yet; deploy #110 and let statehouse start first"

if $has_key; then
	if confirm "Remove max_size_mb from the recent_log block of $CONFIG (backed up first)?"; then
		backup="$CONFIG.bak-$(date +%Y%m%d-%H%M%S)"
		$SUDO cp -p "$CONFIG" "$backup"
		# Drop max_size_mb lines inside the recent_log block only. Written
		# to a temp file, then copied over the config so it keeps its owner
		# and mode.
		new="$(mktemp)"
		trap 'rm -f "$new"' EXIT
		$SUDO awk '/^recent_log:/{f=1;print;next} f&&/^[^[:space:]#]/{f=0} f&&/^[[:space:]]+max_size_mb:/{next} {print}' "$CONFIG" >"$new"
		[[ -s "$new" ]] || die "the edited config came out empty; nothing changed"
		$SUDO cp "$new" "$CONFIG"
		if $SUDO awk '/^recent_log:/{f=1;next} f&&/^[^[:space:]#]/{f=0} f' "$CONFIG" | grep -Eq '^[[:space:]]+max_size_mb:'; then
			die "max_size_mb still present after the edit; the backup is $backup"
		fi
		info "removed max_size_mb (backup: $backup); takes effect at the next restart"
	else
		info "kept max_size_mb"
	fi
else
	info "max_size_mb: already gone"
fi

if $has_tmp; then
	if confirm "Remove leftover $tmp?"; then
		$SUDO rm -f "$tmp"
		info "removed $tmp"
	else
		info "kept $tmp"
	fi
else
	info "no leftover tmp file"
fi

info "done"

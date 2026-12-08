#!/bin/sh
# seed-egress.sh — write the state a fresh egress stack needs, exactly once.
#
# WHY THIS EXISTS. Three components share one directory layout and none of them
# can create the other's half: the gateway reads config.json, the core reads
# egress/config.yaml, and the builder reads subscriptions.json. On a fresh host
# the first two are missing, so the core refuses to start (its unit has
# ConditionPathExists on the profile) and the gateway has no controller to
# rotate. The refresh runs only after a full interval, so the profile is not
# recreated at start either. This script writes the minimum each side needs.
#
# WHAT IT DOES NOT DO: install a binary, start a unit, write a subscription, or
# touch a file that already exists. State belongs to the operator, and a re-run
# after an upgrade must not throw away edits made in the panel.
#
# The profile written here is the IDLE one: one selector named `egress`, one
# named `probe`, both holding DIRECT, and the listener the gateway probes
# through. It is replaced wholesale by the first refresh; until then the stack
# is up and traffic leaves through the host's own route.
#
# Usage:
#   ./scripts/seed-egress.sh --bin-dir "$HOME/.local/bin"
#   ./scripts/seed-egress.sh --config-dir /etc/providermux --bin-dir /usr/local/bin
#
# Options:
#   --config-dir DIR   where config.json lives (default $XDG_CONFIG_HOME/providermux)
#   --bin-dir DIR      where proxprobe lives (default: proxprobe from PATH)
#   --controller URL   the core's controller (default http://127.0.0.1:9091)
#   --listen ADDR      the gateway's listen address (default 127.0.0.1:8787)
#   --check MODE       liveness check: tcp, http, none (default tcp)
#   -h, --help         this text
#
# Exit codes: 0 — the state exists (written now or already there); 1 — a path
# is missing or a file cannot be written.
set -eu

config_dir="${XDG_CONFIG_HOME:-$HOME/.config}/providermux"
bin_dir=""
controller="http://127.0.0.1:9091"
listen="127.0.0.1:8787"
check="tcp"

while [ "$#" -gt 0 ]; do
	case "$1" in
	--config-dir)
		[ "$#" -ge 2 ] || { echo "seed: --config-dir needs a value" >&2; exit 1; }
		config_dir=$2
		shift 2
		;;
	--bin-dir)
		[ "$#" -ge 2 ] || { echo "seed: --bin-dir needs a value" >&2; exit 1; }
		bin_dir=$2
		shift 2
		;;
	--controller)
		[ "$#" -ge 2 ] || { echo "seed: --controller needs a value" >&2; exit 1; }
		controller=$2
		shift 2
		;;
	--listen)
		[ "$#" -ge 2 ] || { echo "seed: --listen needs a value" >&2; exit 1; }
		listen=$2
		shift 2
		;;
	--check)
		[ "$#" -ge 2 ] || { echo "seed: --check needs a value" >&2; exit 1; }
		check=$2
		shift 2
		;;
	-h | --help)
		sed -n '2,30p' "$0" | sed 's/^# \{0,1\}//'
		exit 0
		;;
	*)
		echo "seed: unknown argument $1" >&2
		exit 1
		;;
	esac
done

case "$check" in
tcp | http | none) ;;
*)
	echo "seed: --check is tcp, http or none, not $check" >&2
	exit 1
	;;
esac

if [ -n "$bin_dir" ]; then
	proxprobe="$bin_dir/proxprobe"
else
	proxprobe=$(command -v proxprobe 2>/dev/null || true)
	[ -n "$proxprobe" ] || {
		echo "seed: proxprobe is not on PATH; pass --bin-dir" >&2
		exit 1
	}
fi

[ -x "$proxprobe" ] || {
	echo "seed: no executable at $proxprobe" >&2
	exit 1
}

egress_dir="$config_dir/egress"
config_file="$config_dir/config.json"
profile_file="$egress_dir/config.yaml"
subs_file="$config_dir/subscriptions.json"

mkdir -p -m 700 "$config_dir" "$egress_dir"

# The gateway's base layer. Written only when absent: on an existing install the
# operator's transport, providers and keys win, and a seed over them would be a
# silent reset. The refresh command is the absolute path, because a user unit
# does not inherit an interactive PATH.
if [ ! -e "$config_file" ]; then
	cat >"$config_file" <<EOF
{
  "mode": "local",
  "listen": "$listen",
  "credential": "anonymous",
  "transport": "proxy",
  "transport_settings": {
    "url": "http://127.0.0.1:7891"
  },
  "rotation": {
    "controller": "$controller",
    "group": "egress",
    "probe_count": 6,
    "probe_url": "https://1.1.1.1/cdn-cgi/trace"
  },
  "egress_refresh": {
    "enable": true,
    "check": "$check",
    "command": "$proxprobe",
    "interval": "24h",
    "out": "$egress_dir",
    "subscriptions": "$subs_file"
  },
  "providers": {
    "opencode": {
      "type": "opencode"
    }
  }
}
EOF
	chmod 600 "$config_file"
	echo "seed: wrote $config_file"
else
	echo "seed: kept $config_file"
fi

# The core's profile. The shape mirrors what proxprobe emits, reduced to what
# the controller and the gateway read before the first refresh: the selector it
# rotates, the probe selector, the listener behind it, and DIRECT as the only
# member. geodata is not needed because the only rule is MATCH.
if [ ! -e "$profile_file" ]; then
	cat >"$profile_file" <<'EOF'
# Written by scripts/seed-egress.sh. Replaced by the first refresh.
mixed-port: 7891
bind-address: 127.0.0.1
external-controller: 127.0.0.1:9091
mode: rule
log-level: warning
profile:
  store-selected: false
proxies: []
proxy-groups:
  - name: egress
    type: select
    proxies:
      - DIRECT
  - name: probe
    type: select
    proxies:
      - DIRECT
listeners:
  - name: probe
    type: mixed
    listen: 127.0.0.1
    port: 17891
    proxy: probe
rules:
  - MATCH,egress
EOF
	chmod 600 "$profile_file"
	echo "seed: wrote $profile_file"
else
	echo "seed: kept $profile_file"
fi

# The panel's own store: an empty list, not a missing file, because the refresh
# validates the path and the panel writes here. 0600 because a subscription URL
# is a credential.
if [ ! -e "$subs_file" ]; then
	printf '%s\n' '{"dedupe":"none","items":[]}' >"$subs_file"
	chmod 600 "$subs_file"
	echo "seed: wrote $subs_file"
else
	echo "seed: kept $subs_file"
fi

cat <<EOF

seed: done.
  config     $config_file
  profile    $profile_file
  sources    $subs_file

Next: add a subscription in the panel, or leave the direct exit as it is.
EOF

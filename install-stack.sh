#!/bin/sh
# install-stack.sh — install and bring up the whole egress stack on systemd.
#
# WHAT THIS IS. One entry point for the three processes that make an exit the
# gateway can move: the core (mihomo), the builder (proxprobe) and the gateway
# (providermux). On NixOS the modules own the binaries and the units; everywhere
# else there is no declaration to lean on, so this script builds the two Go
# binaries, downloads the core, seeds the state, writes user units, starts them
# in the only order that works and proves the result.
#
# WHAT IT DELIBERATELY DOES NOT DO:
#   - it does not write to /usr, /etc, or a Nix profile;
#   - it does not overwrite config.json, egress/config.yaml or
#     subscriptions.json that already exist;
#   - it does not write a refresh timer: the daemon owns the interval, and a
#     second owner would restart the core and drop live tunnels;
#   - on NixOS it refuses by default (pass --force for a user-level install).
#
# Usage:
#   ./install-stack.sh                    build, install into ~/.local, start
#   ./install-stack.sh --no-start         install only, start by hand
#   ./install-stack.sh --no-units         binaries and state only
#   ./install-stack.sh --uninstall        stop and remove what this script wrote
#   ./install-stack.sh --uninstall --purge  also remove config and state
#
# Options:
#   --prefix DIR        install prefix (default $HOME/.local)
#   --bin-dir DIR       where binaries go (default $PREFIX/bin)
#   --config-dir DIR    where config.json lives (default $XDG_CONFIG_HOME/providermux)
#   --core-version V    mihomo release tag (default v1.19.34)
#   --providermux-src D source checkout (default: this repository)
#   --proxprobe-src D   source checkout (default: ../proxprobe, else clone)
#   --token T           control token, for a server-mode config
#   --no-build          use existing binaries in --bin-dir
#   --no-units          do not write or touch systemd units
#   --no-start          write units but do not enable or start them
#   --no-refresh        do not trigger the first rebuild of the node list
#   --force             allow a user-level install on NixOS
#   -h, --help          this text
#
# Environment:
#   PROVIDERMUX_SRC, PROXPROBE_SRC — same as the flags.
set -eu

say() { echo "install: $*"; }
die() {
	echo "install: $*" >&2
	exit 1
}

prefix="${PREFIX:-$HOME/.local}"
bindir=""
config_dir="${XDG_CONFIG_HOME:-$HOME/.config}/providermux"
core_version="${MIHOMO_VERSION:-v1.19.34}"
providermux_src="${PROVIDERMUX_SRC:-}"
proxprobe_src="${PROXPROBE_SRC:-}"
token="${PROVIDERMUX_TOKEN:-}"
build=1
units=1
start=1
refresh=1
force=0
uninstall=0
purge=0

case "$0" in
*/*) repo_dir=${0%/*} ;;
*) repo_dir=. ;;
esac
repo_dir=$(CDPATH= cd -- "$repo_dir" && pwd)

while [ "$#" -gt 0 ]; do
	case "$1" in
	--prefix)
		[ "$#" -ge 2 ] || die "--prefix needs a value"
		prefix=$2
		shift 2
		;;
	--bin-dir)
		[ "$#" -ge 2 ] || die "--bin-dir needs a value"
		bindir=$2
		shift 2
		;;
	--config-dir)
		[ "$#" -ge 2 ] || die "--config-dir needs a value"
		config_dir=$2
		shift 2
		;;
	--core-version)
		[ "$#" -ge 2 ] || die "--core-version needs a value"
		core_version=$2
		shift 2
		;;
	--providermux-src)
		[ "$#" -ge 2 ] || die "--providermux-src needs a value"
		providermux_src=$2
		shift 2
		;;
	--proxprobe-src)
		[ "$#" -ge 2 ] || die "--proxprobe-src needs a value"
		proxprobe_src=$2
		shift 2
		;;
	--token)
		[ "$#" -ge 2 ] || die "--token needs a value"
		token=$2
		shift 2
		;;
	--no-build) build=0; shift ;;
	--no-units) units=0; shift ;;
	--no-start) start=0; shift ;;
	--no-refresh) refresh=0; shift ;;
	--force) force=1; shift ;;
	--uninstall) uninstall=1; shift ;;
	--purge) purge=1; shift ;;
	-h | --help)
		sed -n '2,45p' "$0" | sed 's/^# \{0,1\}//'
		exit 0
		;;
	*)
		die "unknown argument $1"
		;;
	esac
done

[ -n "$bindir" ] || bindir="$prefix/bin"
units_dir="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"

if [ -e /etc/NIXOS ] && [ "$force" -eq 0 ]; then
	die "this is NixOS: the modules own the binaries and the units.
       Use the NixOS section of docs/runbooks/stack-install.md, or pass --force
       to install user-level binaries into $bindir instead."
fi

# --- uninstall -------------------------------------------------------------

if [ "$uninstall" -eq 1 ]; then
	if [ "$units" -eq 1 ] && command -v systemctl >/dev/null 2>&1; then
		say "stopping units"
		systemctl --user disable --now providermux.service mihomo-egress.service 2>/dev/null || true
		rm -f "$units_dir/providermux.service" "$units_dir/mihomo-egress.service"
		systemctl --user daemon-reload 2>/dev/null || true
	fi
	for bin in providermux proxprobe mihomo; do
		path="$bindir/$bin"
		[ -e "$path" ] || continue
		resolved=$(readlink -f "$path" 2>/dev/null || printf '%s' "$path")
		case "$resolved" in
		/nix/store/*) say "kept $path (owned by Nix)" ;;
		*)
			rm -f "$path"
			say "removed $path"
			;;
		esac
	done
	if [ "$purge" -eq 1 ]; then
		rm -rf "$config_dir"
		say "removed $config_dir"
	else
		say "kept state in $config_dir (--purge removes it)"
	fi
	exit 0
fi

# --- dependencies ----------------------------------------------------------

command -v curl >/dev/null 2>&1 || die "curl is required"
command -v gzip >/dev/null 2>&1 || die "gzip is required"
if [ "$build" -eq 1 ]; then
	command -v go >/dev/null 2>&1 || die "go is required to build; pass --no-build with existing binaries"
fi
if [ "$units" -eq 1 ] || [ "$start" -eq 1 ]; then
	command -v systemctl >/dev/null 2>&1 || die "systemd is required; pass --no-units --no-start to install binaries only"
fi

mkdir -p "$bindir"

# --- sources ---------------------------------------------------------------

cache_dir="${XDG_CACHE_HOME:-$HOME/.cache}/providermux-stack"
mkdir -p "$cache_dir"

# clone_or_update URL DIR — a cache checkout that follows the branch head.
clone_or_update() {
	url=$1
	dir=$2
	if [ -d "$dir/.git" ]; then
		say "updating $dir"
		git -C "$dir" fetch --depth 1 origin >/dev/null 2>&1 || die "cannot fetch $url"
		git -C "$dir" reset --hard FETCH_HEAD >/dev/null 2>&1 || die "cannot reset $dir"
	else
		say "cloning $url"
		git clone --depth 1 "$url" "$dir" >/dev/null 2>&1 || die "cannot clone $url"
	fi
}

if [ -z "$providermux_src" ]; then
	if [ -f "$repo_dir/go.mod" ] && grep -q '^module providermux$' "$repo_dir/go.mod"; then
		providermux_src=$repo_dir
	else
		providermux_src="$cache_dir/providermux"
		clone_or_update https://github.com/kyomufs/providermux.git "$providermux_src"
	fi
fi
[ -f "$providermux_src/go.mod" ] || die "no go.mod in $providermux_src"

if [ -z "$proxprobe_src" ]; then
	sibling="$repo_dir/../proxprobe"
	if [ -f "$sibling/go.mod" ] && grep -q '^module github.com/kyomufs/proxprobe$' "$sibling/go.mod"; then
		proxprobe_src=$sibling
	else
		proxprobe_src="$cache_dir/proxprobe"
		clone_or_update https://github.com/kyomufs/proxprobe.git "$proxprobe_src"
	fi
fi
[ -f "$proxprobe_src/go.mod" ] || die "no go.mod in $proxprobe_src"

# --- binaries --------------------------------------------------------------

build_bin() {
	src=$1
	pkg=$2
	out=$3
	var=$4
	rev=$(git -C "$src" rev-parse --short HEAD 2>/dev/null || echo dev)
	say "building $out ($rev)"
	(cd "$src" && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X $var=$rev" -o "$out.tmp" "$pkg") ||
		die "build failed in $src"
	chmod 755 "$out.tmp"
	mv "$out.tmp" "$out"
}

if [ "$build" -eq 1 ]; then
	build_bin "$providermux_src" ./cmd/providermux "$bindir/providermux" main.buildVersion
	build_bin "$proxprobe_src" ./cmd/proxprobe "$bindir/proxprobe" main.version
else
	[ -x "$bindir/providermux" ] || die "--no-build needs $bindir/providermux"
	[ -x "$bindir/proxprobe" ] || die "--no-build needs $bindir/proxprobe"
fi

# The core is a release download, not a build: it is a large dependency with its
# own release cadence, and building it would need the very toolchain the core
# is meant to spare the gateway from.
case "$(uname -m)" in
x86_64) core_arch=amd64 ;;
aarch64 | arm64) core_arch=arm64 ;;
i386 | i686) core_arch=386 ;;
*) die "no mihomo release for $(uname -m)" ;;
esac

if [ -x "$bindir/mihomo" ] && "$bindir/mihomo" -v 2>/dev/null | grep -qF "$core_version"; then
	say "core $core_version already in place"
else
	asset="mihomo-linux-$core_arch-$core_version.gz"
	url="https://github.com/MetaCubeX/mihomo/releases/download/$core_version/$asset"
	say "downloading $url"
	curl -fsSL "$url" | gzip -dc >"$bindir/mihomo.tmp" || die "cannot download $url"
	chmod 755 "$bindir/mihomo.tmp"
	mv "$bindir/mihomo.tmp" "$bindir/mihomo"
fi

# --- state ----------------------------------------------------------------

# Seeding is a separate script because the same state is needed on NixOS, where
# this installer refuses to run.
"$repo_dir/scripts/seed-egress.sh" --config-dir "$config_dir" --bin-dir "$bindir" ||
	die "seeding failed"

# --- units ----------------------------------------------------------------

write_unit() {
	path=$1
	if [ -e "$path" ] && ! grep -q '^# generated by install-stack.sh$' "$path"; then
		cp "$path" "$path.bak"
		say "backed up $path to $path.bak"
	fi
	cat >"$path"
	say "wrote $path"
}

if [ "$units" -eq 1 ]; then
	mkdir -p "$units_dir"
	write_unit "$units_dir/mihomo-egress.service" <<EOF
# generated by install-stack.sh
[Unit]
Description=mihomo core for the providermux egress
ConditionPathExists=$config_dir/egress/config.yaml
After=network-online.target

[Service]
ExecStart=$bindir/mihomo -d $config_dir/egress
Restart=on-failure
RestartSec=2

[Install]
WantedBy=default.target
EOF

	write_unit "$units_dir/providermux.service" <<EOF
# generated by install-stack.sh
[Unit]
Description=providermux gateway
After=mihomo-egress.service
Wants=mihomo-egress.service

[Service]
ExecStart=$bindir/providermux up
Restart=on-failure
RestartSec=5

[Install]
WantedBy=default.target
EOF
fi

# --- start -----------------------------------------------------------------

# wait_http URL SECONDS — poll until the URL answers 2xx.
wait_http() {
	url=$1
	seconds=$2
	deadline=$(( $(date +%s) + seconds ))
	while [ "$(date +%s)" -lt "$deadline" ]; do
		if curl -fsS -o /dev/null "$url" 2>/dev/null; then
			return 0
		fi
		sleep 1
	done
	return 1
}

# gw — curl against the local gateway, with the token when one was given.
gw() {
	if [ -n "$token" ]; then
		curl -fsS -H "Authorization: Bearer $token" "$@"
	else
		curl -fsS "$@"
	fi
}

if [ "$start" -eq 1 ]; then
	say "enabling and starting units"
	systemctl --user daemon-reload
	systemctl --user enable providermux.service mihomo-egress.service >/dev/null
	systemctl --user restart mihomo-egress.service
	wait_http "http://127.0.0.1:9091/version" 15 || die "the core did not open its controller on 127.0.0.1:9091"
	systemctl --user restart providermux.service
	wait_http "http://127.0.0.1:8787/v1/models" 20 || die "the gateway did not answer on 127.0.0.1:8787"
fi

# --- first refresh ---------------------------------------------------------

subs_file="$config_dir/subscriptions.json"
if [ "$refresh" -eq 1 ] && [ -e "$subs_file" ] && ! grep -q '"items":[[:space:]]*\[\]' "$subs_file"; then
	say "triggering the first rebuild of the node list"
	if gw -X POST "http://127.0.0.1:8787/_control/exit/refresh" >/dev/null 2>&1; then
		deadline=$(( $(date +%s) + 300 ))
		while [ "$(date +%s)" -lt "$deadline" ]; do
			body=$(gw "http://127.0.0.1:8787/_control/exit" 2>/dev/null || true)
			case "$body" in
			*'"running":false'*) break ;;
			esac
			sleep 3
		done
		case "$body" in
		*'"error":"'*)
			say "WARNING: the rebuild failed; the direct exit stays in place"
			printf '%s\n' "$body" | head -c 400
			echo
			;;
		*) say "node list rebuilt" ;;
		esac
	else
		say "WARNING: could not start the rebuild"
	fi
elif [ "$refresh" -eq 1 ]; then
	say "no subscriptions yet; the direct exit stays in place"
fi

# --- proof -----------------------------------------------------------------

# A stack that was not started cannot answer; the smoke check would report the
# absence as a failure of the install. Print the command instead.
if [ "$start" -eq 0 ]; then
	say "smoke skipped: nothing was started; run scripts/smoke-egress.sh after starting"
elif [ -x "$repo_dir/scripts/smoke-egress.sh" ]; then
	if [ -n "$token" ]; then
		"$repo_dir/scripts/smoke-egress.sh" --token "$token" || die "the smoke check failed"
	else
		"$repo_dir/scripts/smoke-egress.sh" || die "the smoke check failed"
	fi
fi

cat <<EOF

install: done.
  binaries   $bindir/{providermux,proxprobe,mihomo}
  state      $config_dir
  units      $units_dir/{providermux,mihomo-egress}.service

Next:
  panel      http://127.0.0.1:8787/_control/ui
  status     $bindir/providermux status
  exit       curl -s http://127.0.0.1:8787/_control/exit
  boot       loginctl enable-linger "$USER"   # start before login
EOF

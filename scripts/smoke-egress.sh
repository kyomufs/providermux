#!/bin/sh
# smoke-egress.sh — prove that the three processes form one working exit.
#
# The checks are the contract, not a health check of one binary: a core without
# a group, a gateway without a core, or a group with no nodes all look "up" to
# systemd. This script asks each side the question the other side depends on.
#
# Options:
#   --gateway URL      gateway base (default http://127.0.0.1:8787)
#   --controller URL   core controller base (default http://127.0.0.1:9091)
#   --group NAME       selector group (default egress)
#   --token TOKEN      control token for a server-mode gateway
#
# Exit codes: 0 — every check passed; 1 — the first failure, named.
set -eu

gateway="http://127.0.0.1:8787"
controller="http://127.0.0.1:9091"
group="egress"
token="${PROVIDERMUX_TOKEN:-}"

while [ "$#" -gt 0 ]; do
	case "$1" in
	--gateway)
		[ "$#" -ge 2 ] || { echo "smoke: --gateway needs a value" >&2; exit 2; }
		gateway=$2
		shift 2
		;;
	--controller)
		[ "$#" -ge 2 ] || { echo "smoke: --controller needs a value" >&2; exit 2; }
		controller=$2
		shift 2
		;;
	--group)
		[ "$#" -ge 2 ] || { echo "smoke: --group needs a value" >&2; exit 2; }
		group=$2
		shift 2
		;;
	--token)
		[ "$#" -ge 2 ] || { echo "smoke: --token needs a value" >&2; exit 2; }
		token=$2
		shift 2
		;;
	-h | --help)
		sed -n '2,13p' "$0" | sed 's/^# \{0,1\}//'
		exit 0
		;;
	*)
		echo "smoke: unknown argument $1" >&2
		exit 2
		;;
	esac
done

gateway=${gateway%/}
controller=${controller%/}

# One wrapper, so the token never appears in the URL or in the output.
if [ -n "$token" ]; then
	fetch() { curl -sS -m 10 -H "Authorization: Bearer $token" "$@"; }
else
	fetch() { curl -sS -m 10 "$@"; }
fi

fail() {
	echo "smoke: FAILED: $*" >&2
	exit 1
}

code_of() {
	fetch -o /dev/null -w '%{http_code}' "$1" 2>/dev/null || true
}

body_of() {
	fetch "$1" 2>/dev/null || true
}

# 1. the core answers its controller and the group exists.
encoded_group=$(printf '%s' "$group" | sed 's|/|%2F|g')
code=$(code_of "$controller/proxies/$encoded_group")
[ "$code" = 200 ] || fail "controller $controller/proxies/$group answered $code"
body=$(body_of "$controller/proxies/$encoded_group")
case "$body" in
*'"all"'*) ;;
*) fail "controller answered, but /proxies/$group has no node list" ;;
esac
echo "ok   core: controller has group $group"

# 2. the gateway serves the model surface (401 means a token is required).
code=$(code_of "$gateway/v1/models")
[ "$code" = 200 ] || fail "gateway $gateway/v1/models answered $code (server mode needs --token)"
echo "ok   gateway: /v1/models answers 200"

# 3. the exit state names the same group and is not reporting an error.
body=$(body_of "$gateway/_control/exit")
[ -n "$body" ] || fail "gateway /_control/exit returned nothing"
# The control surface pretty-prints its JSON, so every match allows spaces.
printf '%s' "$body" | grep -qE '"group":[[:space:]]*"'"$group"'"' ||
	fail "/_control/exit does not name group $group"
printf '%s' "$body" | grep -qE '"error":[[:space:]]*"[^"]' &&
	fail "/_control/exit reports an error: $(printf '%s' "$body" | sed -n 's/.*"error":[[:space:]]*"\([^"]*\)".*/\1/p')"
printf '%s' "$body" | grep -qE '"running":[[:space:]]*false' ||
	fail "/_control/exit is still rebuilding (running is not false)"
echo "ok   gateway: exit uses group $group, no error, not rebuilding"

# 4. status answers, so the panel is not looking at a dead daemon.
code=$(code_of "$gateway/_control/status")
[ "$code" = 200 ] || fail "gateway /_control/status answered $code"
echo "ok   gateway: /_control/status answers 200"

echo "smoke: ok (4 checks)"

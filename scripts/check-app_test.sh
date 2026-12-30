#!/usr/bin/env bash
# Tests scripts/check-app.sh against a stand-in curl that answers as the API
# does, so it needs no stack, no Docker and no .env of its own.
# Runs on Linux, macOS (bash 3.2) and Git Bash.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

failures=0
check() { # check <description> <command...>
  local what=$1
  shift
  if "$@"; then
    printf 'ok    %s\n' "$what"
  else
    printf 'FAIL  %s\n%s\n' "$what" "$out"
    failures=$((failures + 1))
  fi
}

password=test-only-password
printf 'INFRASCOPE_ADMIN_USER=admin\nINFRASCOPE_ADMIN_PASSWORD=%s\nDASHBOARD_PORT=18080\n' "$password" >"$work/env"

# HAS lists the signals "checkout" has sent; LOGIN is the login's status;
# DOWN=1 is a stack that is not running; BROKEN=1 an API that errors.
mkdir "$work/bin"
cat >"$work/bin/curl" <<'STUB'
#!/bin/bash
printf '%s\n' "$*" >>"$CALLS"
[ -z "${DOWN:-}" ] || exit 7
url=
for arg in "$@"; do case $arg in http://*) url=$arg ;; esac; done
has() { case " ${HAS:-} " in *" $1 "*) return 0 ;; *) return 1 ;; esac; }
case $url in
  http://localhost:18080/api/v1/status) echo '{"status":"ok"}' ;;
  */auth/login) cat >"$CALLS.body"; printf '%s' "${LOGIN:-204}" ;;
  *) [ -z "${BROKEN:-}" ] || exit 22 ;;
esac
case $url in
  */traces) if has traces; then echo '{"traces":[{"trace_id":"ab"}],"next_cursor":null}'; else echo '{"traces":[],"next_cursor":null}'; fi ;;
  */logs) if has logs; then echo '{"logs":[{"timestamp":"t"}],"next_cursor":null}'; else echo '{"logs":[],"next_cursor":null}'; fi ;;
  */services) if has metrics; then echo '{"services":[{"name":"checkout"}]}'; else echo '{"services":[{"name":"checkout-old"}]}'; fi ;;
esac
STUB
chmod +x "$work/bin/curl"

out=
status=0
run() { # run <service> [NAME=value...]: sets $out and $status
  local service=$1
  shift
  : >"$work/calls"
  status=0
  out=$(env PATH="$work/bin:$PATH" CALLS="$work/calls" ENV_FILE="$work/env" WAIT=0 "$@" \
    "$BASH" "$root/scripts/check-app.sh" "$service" 2>&1) || status=$?
}
has() { case $out in *"$1"*) return 0 ;; *) return 1 ;; esac; }
not() { ! "$@"; }

run checkout HAS="traces metrics logs"
check "everything arrived: exits 0" [ "$status" -eq 0 ]
check "says the app is connected" has "'checkout' is connected"
check "sends the login from .env" grep -q "\"password\":\"$password\"" "$work/calls.body"
check "keeps the password off the command line" not grep -q "$password" "$work/calls"
check "never prints the password" not has "$password"

run checkout HAS="traces metrics"
check "logs are optional: exits 0" [ "$status" -eq 0 ]
check "says there are no logs" has "note: no logs"

run checkout HAS="traces logs"
check "metrics missing: exits 1" [ "$status" -eq 1 ]
check "names the metric setting" has "OTEL_SEMCONV_STABILITY_OPT_IN=http"

run checkout HAS="metrics"
check "traces missing: exits 1" [ "$status" -eq 1 ]
check "names the trace setting" has "OTEL_TRACES_EXPORTER"

# Logs alone: the framework is not instrumented, whatever the variables say.
run checkout HAS="logs"
check "only logs: exits 1" [ "$status" -eq 1 ]
check "only logs: says the framework is not instrumented" has "nothing instruments the app's web framework"
check "only logs: names bootstrap's order" has "after the app's own"
check "only logs: does not blame the metric settings" not has "OTEL_SEMCONV_STABILITY_OPT_IN"
check "only logs: does not say the app is connected" not has "is connected"

run checkout HAS=""
check "nothing arrived: exits 1" [ "$status" -eq 1 ]
check "gives the checklist" has "Check, in this order"
check "a longer name is not taken for this one" has "Services that are reporting: checkout-old"

run checkout LOGIN=401
check "a refused login: exits 1" [ "$status" -eq 1 ]
check "points to the runbook" has "docs/runbook.md"

run checkout DOWN=1
check "a stopped stack: exits 1" [ "$status" -eq 1 ]
check "says how to start it" has "make up-core"

run checkout BROKEN=1
check "an API error: exits 1" [ "$status" -eq 1 ]
check "is not reported as missing data" not has "Nothing from"

run 'bad"name'
check "an unusable name is refused" has "service name: use"

if [ "$failures" -gt 0 ]; then
  printf '\n%d check(s) failed.\n' "$failures"
  exit 1
fi
printf '\nAll app check tests passed.\n'

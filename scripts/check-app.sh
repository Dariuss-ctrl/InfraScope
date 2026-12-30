#!/usr/bin/env bash
# Tells you whether your own app's telemetry reaches InfraScope, and what to
# change when it does not (docs/connect-your-app.md).
#
#   scripts/check-app.sh <service name>     # the app's OTEL_SERVICE_NAME
#   WAIT=0 scripts/check-app.sh checkout    # look once instead of for 90 s
#
# It logs in through the dashboard with the account in .env and asks the same
# API the pages use, so "ok" here means the page has data. Runs on Linux,
# macOS (bash 3.2) and Git Bash. The password is never printed or passed on a
# command line.
set -euo pipefail

cd "$(dirname "$0")/.."

ENV_FILE="${ENV_FILE:-.env}"
env_value() {
  local value=${!1:-}
  if [[ -z $value ]]; then
    value=$(grep -E "^$1=" "$ENV_FILE" 2>/dev/null | tail -n 1 | cut -d= -f2- || true)
  fi
  echo "${value:-$2}"
}
fail() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "ok:   $*"; }

service=${1:-}
[[ -n $service ]] || fail "usage: scripts/check-app.sh <service name>, the app's OTEL_SERVICE_NAME"
# Names are compared inside JSON, so keep to characters JSON never escapes.
[[ $service =~ ^[A-Za-z0-9._/:-]{1,128}$ ]] || fail "service name: use letters, digits and . _ / : -"
WAIT=${WAIT:-90}
[[ $WAIT =~ ^[0-9]+$ ]] || fail "WAIT must be a whole number of seconds"
command -v curl >/dev/null || fail "curl is needed"
[[ -f $ENV_FILE ]] || fail "$ENV_FILE is missing; run make setup, then make up-core"

DASHBOARD="http://localhost:$(env_value DASHBOARD_PORT 8080)"
API="$DASHBOARD/api/v1"
HTTP_PORT=$(env_value OTLP_HTTP_PORT 4318)
GRPC_PORT=$(env_value OTLP_GRPC_PORT 4317)

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
jar=$work/cookies

status=$(curl -sS --max-time 10 "$API/status" 2>/dev/null) ||
  fail "InfraScope is not answering at $DASHBOARD. Start it with make up-core"
if ! grep -q '"status":"ok"' <<<"$status"; then
  echo "note: part of InfraScope is down, which may be the cause: see $DASHBOARD/status"
fi

json_escape() {
  local s=${1//\\/\\\\}
  printf '%s' "${s//\"/\\\"}"
}
code=$(printf '{"username":"%s","password":"%s"}' \
  "$(json_escape "$(env_value INFRASCOPE_ADMIN_USER admin)")" \
  "$(json_escape "$(env_value INFRASCOPE_ADMIN_PASSWORD "")")" |
  curl -sS --max-time 10 -o /dev/null -w '%{http_code}' -c "$jar" \
    -H 'Content-Type: application/json' --data-binary @- "$API/auth/login") || code=000
case $code in
  204) ;;
  401) fail "the login in $ENV_FILE was refused; see 'Logging in fails' in docs/runbook.md" ;;
  429) fail "too many login attempts; wait a minute and try again" ;;
  *) fail "login answered HTTP $code" ;;
esac

# get <path> [curl args]: a logged-in GET. An API error stops the check, so
# "no data" is never reported when the question could not be asked.
get() {
  local path=$1
  shift
  curl -sS --fail --max-time 20 -G -b "$jar" "$@" "$API/$path" 2>/dev/null ||
    fail "the API could not answer /$path; see $DASHBOARD/status"
}

traces=no metrics=no logs=no services=
look() {
  local body
  if [[ $traces = no ]]; then
    body=$(get traces --data-urlencode "service=$service" -d limit=1)
    case $body in *'"trace_id"'*) traces=yes ;; esac
  fi
  if [[ $metrics = no ]]; then
    services=$(get services)
    case $services in *"\"name\":\"$service\""*) metrics=yes ;; esac
  fi
  if [[ $logs = no ]]; then
    body=$(get logs --data-urlencode "service=$service" -d limit=1)
    case $body in *'"timestamp"'*) logs=yes ;; esac
  fi
}

deadline=$((SECONDS + WAIT))
look
if [[ $traces = no || $metrics = no ]] && [[ $WAIT -gt 0 ]]; then
  echo "Waiting up to ${WAIT}s for '$service'. Send your app a few requests now..."
  while [[ $traces = no || $metrics = no ]] && [[ $SECONDS -lt $deadline ]]; do
    sleep 5
    look
  done
fi

if [[ $traces = yes ]]; then pass "traces arrived"; else echo "MISSING: traces"; fi
if [[ $metrics = yes ]]; then pass "request metrics arrived"; else echo "MISSING: request metrics"; fi
if [[ $logs = yes ]]; then
  pass "logs arrived"
else
  echo "note: no logs (optional; docs/connect-your-app.md says which loggers send them)"
fi

if [[ $traces = yes && $metrics = yes ]]; then
  echo
  echo "'$service' is connected: $DASHBOARD/services"
  echo "If its charts say 'No data', set OTEL_METRIC_EXPORT_INTERVAL=15000 and restart the app."
  exit 0
fi

echo
if [[ $traces = no && $metrics = no && $logs = no ]]; then
  cat <<EOF
Nothing from '$service' in the last hour. Check, in this order:
  1. The app was restarted after setting the variables, and has had requests.
  2. OTEL_SERVICE_NAME is exactly '$service'.
  3. OTEL_EXPORTER_OTLP_ENDPOINT fits OTEL_EXPORTER_OTLP_PROTOCOL:
     http/protobuf -> http://localhost:$HTTP_PORT, grpc -> http://localhost:$GRPC_PORT
  4. An app in Docker cannot reach localhost: join the infrascope_default
     network and use http://otel-collector:4318.
EOF
  seen=$(grep -o '"name":"[^"]*"' <<<"$services" | cut -d'"' -f4 | tr '\n' ' ' || true)
  if [[ -n $seen ]]; then echo "Services that are reporting: $seen"; fi
elif [[ $traces = no && $metrics = no ]]; then
  # Logs alone mean the SDK runs and exports, but nothing instruments the
  # web framework: the variables are fine, the instrumentation is missing.
  cat <<EOF
Logs from '$service' arrive, but no traces or request metrics: OpenTelemetry
is running, but nothing instruments the app's web framework.
  - Python: run 'opentelemetry-bootstrap -a install' after the app's own
    packages are installed (in a Dockerfile, on a later line). It only adds
    instrumentation for the libraries it finds.
  - Node.js: NODE_OPTIONS must include
    --require @opentelemetry/auto-instrumentations-node/register
  Then restart the app and send it requests. See "Start your app with
  OpenTelemetry" in docs/connect-your-app.md.
EOF
elif [[ $metrics = no ]]; then
  cat <<EOF
The app is connected, but the Services page has no request metrics for it:
  1. Set OTEL_SEMCONV_STABILITY_OPT_IN=http. Python, among others, otherwise
     sends an older metric name that the page does not read.
  2. Set OTEL_METRIC_EXPORT_INTERVAL=15000. The default is 60 s, which also
     leaves the charts empty.
  3. Restart the app, send requests for a minute, and run this again.
An app that serves no HTTP requests has no such metrics. Its traces and logs
still work.
EOF
else
  cat <<EOF
No traces from '$service'. Check that OTEL_TRACES_EXPORTER is not 'none', and
that OpenTelemetry loads before the app's own code (docs/connect-your-app.md).
EOF
fi
exit 1

#!/usr/bin/env bash
# Creates .env for a new checkout: .env.example with a generated password for
# each service and a generated DeployRadar webhook secret. Runs on Linux,
# macOS (bash 3.2) and Git Bash on Windows. `make setup` runs it, and so does
# any make target that needs .env.
#
# An existing .env is never changed. PostgreSQL and ClickHouse keep the
# passwords they were created with, so new ones would lock the stack out of
# its own databases.
#
# It writes a temporary file next to .env and moves it into place only once
# it is complete, so a failure never leaves a half-written .env. No secret is
# ever printed.
set -euo pipefail

cd "$(dirname "$0")/.."

example=.env.example
target=.env
tmp=

fail() {
  printf 'setup: %s\n' "$*" >&2
  exit 1
}

cleanup() {
  if [ -n "$tmp" ]; then
    rm -f "$tmp"
  fi
}
trap cleanup EXIT

# 1. Prerequisites, all reported at once.
missing=()
if ! command -v docker >/dev/null 2>&1; then
  missing+=("docker: install Docker Desktop (macOS, Windows) or Docker Engine (Linux), https://docs.docker.com/get-docker/")
elif ! docker compose version >/dev/null 2>&1; then
  missing+=("Docker Compose v2: 'docker compose version' failed. Install the Compose plugin, https://docs.docker.com/compose/install/ (the old docker-compose v1 is not supported)")
fi
if ! command -v openssl >/dev/null 2>&1; then
  missing+=("openssl: it generates the passwords. Install the openssl package (Linux); macOS and Git Bash include it")
fi
if [ "${#missing[@]}" -gt 0 ]; then
  printf 'setup: missing prerequisites, so .env was not created:\n' >&2
  for m in "${missing[@]}"; do
    printf '  - %s\n' "$m" >&2
  done
  exit 1
fi

# 2. Never overwrite an existing .env.
if [ -e "$target" ]; then
  printf '.env already exists, so setup changed nothing.\n'
  printf 'Keep its passwords: the databases were created with them. To start over\n'
  printf 'with new ones, delete the data too (make reset), then .env, then run setup.\n'
  exit 0
fi
[ -f "$example" ] || fail "$example is missing; run setup from a complete checkout."

# secret prints openssl's random hex, checked, because a failed openssl must
# not quietly become an empty password.
secret() {
  local bytes=$1 value
  value=$(openssl rand -hex "$bytes") || fail "openssl rand failed."
  value=${value%$'\r'}
  [[ $value =~ ^[0-9a-f]+$ ]] && [ "${#value}" -eq $((bytes * 2)) ] ||
    fail "openssl rand did not return $((bytes * 2)) hex characters."
  printf '%s' "$value"
}

# 3 and 4. Copy the example, replacing each change-me value with its own
# password and filling in the webhook secret. umask 077 keeps the file
# private from the moment it exists.
umask 077
tmp=$(mktemp .env.setup.XXXXXX)
while IFS= read -r line || [ -n "$line" ]; do
  line=${line%$'\r'} # a checkout with CRLF line endings
  # Each secret is assigned before it is printed: a failure inside $(...)
  # stops setup only in an assignment, not as an argument to printf.
  if [[ $line =~ ^([A-Za-z_][A-Za-z0-9_]*)=change-me ]]; then
    key=${BASH_REMATCH[1]}
    value=$(secret 16)
    printf '%s=%s\n' "$key" "$value"
  elif [[ $line =~ ^INFRASCOPE_GITHUB_WEBHOOK_SECRET= ]]; then
    value=$(secret 32)
    printf 'INFRASCOPE_GITHUB_WEBHOOK_SECRET=%s\n' "$value"
  else
    printf '%s\n' "$line"
  fi
done <"$example" >"$tmp"

# 6. Any setting still holding change-me, in whatever form, stops setup.
# Only the names are printed. Comment lines may mention change-me.
leftover=$(grep -E '^[[:space:]]*[A-Za-z_][A-Za-z0-9_]*=.*change-me' "$tmp" | cut -d= -f1 || true)
if [ -n "$leftover" ]; then
  fail "these settings still hold a change-me value, so .env was not created: $(printf '%s' "$leftover" | tr '\n' ' ')"
fi

# 5. Owner only, where the file system supports it.
chmod 600 "$tmp" 2>/dev/null || true

[ -e "$target" ] && fail ".env appeared while setup was running; it was left as it is."
mv "$tmp" "$target"
tmp=

# 7. What to do next. No password or secret is printed.
setting() {
  grep -E "^$1=" "$target" | tail -n 1 | cut -d= -f2-
}
port=$(setting DASHBOARD_PORT)
user=$(setting INFRASCOPE_ADMIN_USER)

cat <<EOF
Created .env with a generated password for each service and a DeployRadar
webhook secret. Keep it: the databases are created with these passwords.

  Dashboard:  http://localhost:${port:-8080}
  Username:   ${user:-admin}
  Password:   INFRASCOPE_ADMIN_PASSWORD in .env

Next, start the stack:

  make up         with the demo shop, for the tutorial
  make up-core    InfraScope alone, for your own app (docs/connect-your-app.md)

  Without make: docker compose --env-file .env -f deployments/docker-compose.yml up -d --build --wait
  and for InfraScope alone, add: otel-collector dashboard
EOF

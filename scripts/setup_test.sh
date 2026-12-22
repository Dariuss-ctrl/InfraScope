#!/usr/bin/env bash
# Tests scripts/setup.sh in a temporary copy of the repository, so the real
# .env and Docker volumes are never touched:
#   1. a first run creates .env with fresh secrets and prints none of them
#   2. a second run leaves .env byte for byte as it was
#   3. a missing openssl stops setup with a clear message and no .env
#   4. a change-me value setup cannot replace stops it, leaving no .env
#   5. make config-check accepts the generated .env
# Runs on Linux, macOS (bash 3.2) and Git Bash. The setup runs use a stand-in
# docker that answers only `docker compose version`, so they need no Docker;
# step 5 uses the real one, and is skipped without make and Docker unless
# SETUP_TEST_REQUIRE_CONFIG_CHECK=1.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
copy=$work/repo
mkdir "$copy"

failures=0
ok() { printf 'ok    %s\n' "$*"; }
bad() {
  printf 'FAIL  %s\n' "$*"
  failures=$((failures + 1))
}
check() { # check <description> <command...>
  local what=$1
  shift
  if "$@"; then ok "$what"; else bad "$what"; fi
}

# The working tree, as git sees it: tracked and new files, nothing ignored,
# so neither .env nor node_modules comes along.
(cd "$root" && git ls-files -z --cached --others --exclude-standard | tar --null -T - -cf -) | tar -xf - -C "$copy"
rm -f "$copy/.env"
cp "$copy/.env.example" "$work/env.example.orig"

# The stand-in docker.
fake=$work/fakebin
mkdir "$fake"
cat >"$fake/docker" <<'EOF'
#!/bin/bash
if [ "$1 $2" = "compose version" ]; then
  echo "Docker Compose version v2.99.0-test"
  exit 0
fi
echo "fake docker: only 'compose version' is supported" >&2
exit 1
EOF
chmod +x "$fake/docker"

# A PATH with exactly the tools setup.sh uses, except openssl. Wrappers
# rather than links: a copied Git Bash binary cannot find its DLLs.
noopenssl=$work/noopenssl
mkdir "$noopenssl"
cp "$fake/docker" "$noopenssl/docker"
for tool in dirname mktemp grep cut tr tail chmod mv rm; do
  printf '#!/bin/bash\nexec %q "$@"\n' "$(command -v "$tool")" >"$noopenssl/$tool"
  chmod +x "$noopenssl/$tool"
done

out=
status=0
run_setup() { # run_setup <PATH>: sets $out and $status
  status=0
  out=$(cd "$copy" && PATH=$1 "$BASH" scripts/setup.sh 2>&1) || status=$?
}

# Keywords such as [[ and ! cannot be passed to check, so these wrap them.
is_hex() { [[ $1 =~ ^[0-9a-f]{$2}$ ]]; }
not() { ! "$@"; }
no_temp_file() { ! ls -a "$copy" | grep -q '^\.env\.setup\.'; }
no_env() { [ ! -e "$copy/.env" ]; }
output_has() { case $out in *"$1"*) return 0 ;; *) return 1 ;; esac; }
setting() { grep -E "^$1=" "$copy/.env" | cut -d= -f2-; }

echo "== 1. first run"
run_setup "$fake:$PATH"
check "exits 0" [ "$status" -eq 0 ]
check "creates .env" [ -f "$copy/.env" ]
[ -f "$copy/.env" ] || {
  printf '%s\n' "$out"
  exit 1
}

# Every change-me setting in the example gets 32 hex characters of its own.
keys=$(grep -E '^[A-Za-z_][A-Za-z0-9_]*=change-me' "$copy/.env.example" | cut -d= -f1)
check "the example has change-me settings to replace" [ -n "$keys" ]
values=
for key in $keys; do
  v=$(setting "$key")
  check "$key is 32 hex characters" is_hex "$v" 32
  values="$values$v"$'\n'
done
check "every password is different" [ -z "$(printf '%s' "$values" | sort | uniq -d)" ]
webhook=$(setting INFRASCOPE_GITHUB_WEBHOOK_SECRET)
check "the webhook secret is 64 hex characters" is_hex "$webhook" 64
check "no setting holds change-me" not grep -Eq '^[A-Za-z_][A-Za-z0-9_]*=.*change-me' "$copy/.env"

# Everything else is the example, line for line.
generated="^($(printf '%s\n' "$keys" | tr '\n' '|')INFRASCOPE_GITHUB_WEBHOOK_SECRET)="
same_lines() { cmp -s <(grep -Ev "$generated" "$copy/.env.example") <(grep -Ev "$generated" "$copy/.env"); }
check "every other line is copied unchanged" same_lines
# $((…)) drops the padding macOS wc puts before the count.
check "the line count is unchanged" [ "$(($(wc -l <"$copy/.env")))" -eq "$(($(wc -l <"$copy/.env.example")))" ]

case $(uname -s) in
  MINGW* | MSYS* | CYGWIN*) ok "file mode not checked: Windows has no owner-only mode bits" ;;
  *) check "only the owner can read .env" [ "$(ls -l "$copy/.env" | cut -c1-10)" = "-rw-------" ] ;;
esac

leaked=
for v in $values $webhook; do
  if output_has "$v"; then leaked=yes; fi
done
check "prints no password or secret" [ -z "$leaked" ]
check "prints the dashboard URL" output_has "http://localhost:8080"
check "prints the admin username" output_has "Username:   admin"
check "says where the password is" output_has "INFRASCOPE_ADMIN_PASSWORD in .env"
check "prints the next command" output_has "make up"
check "leaves no temporary file" no_temp_file

echo "== 2. second run"
cp "$copy/.env" "$work/env.first"
run_setup "$fake:$PATH"
check "exits 0" [ "$status" -eq 0 ]
check "says .env exists" output_has ".env already exists"
check "leaves .env byte for byte unchanged" cmp -s "$copy/.env" "$work/env.first"
check "leaves no temporary file" no_temp_file

echo "== 3. missing openssl"
rm "$copy/.env"
run_setup "$noopenssl"
check "exits non-zero" [ "$status" -ne 0 ]
check "names openssl" output_has "openssl"
check "creates no .env" no_env
check "leaves no temporary file" no_temp_file

echo "== 4. a change-me value setup cannot replace"
printf 'QUOTED_PASSWORD="change-me-quoted"\n' >>"$copy/.env.example"
run_setup "$fake:$PATH"
check "exits non-zero" [ "$status" -ne 0 ]
check "names the setting" output_has "QUOTED_PASSWORD"
check "creates no .env" no_env
check "leaves no temporary file" no_temp_file
cp "$work/env.example.orig" "$copy/.env.example"

echo "== 5. make config-check"
run_setup "$fake:$PATH"
if command -v make >/dev/null 2>&1 && docker compose version >/dev/null 2>&1; then
  if config=$(make -C "$copy" config-check 2>&1); then
    ok "make config-check accepts the generated .env"
  else
    printf '%s\n' "$config"
    bad "make config-check accepts the generated .env"
  fi
elif [ "${SETUP_TEST_REQUIRE_CONFIG_CHECK:-}" = 1 ]; then
  bad "make config-check: make or Docker Compose is missing"
else
  ok "make config-check skipped: make or Docker Compose is missing"
fi

if [ "$failures" -gt 0 ]; then
  printf '\n%d check(s) failed. Last setup output:\n%s\n' "$failures" "$out"
  exit 1
fi
printf '\nAll setup checks passed.\n'

#!/bin/bash
set -euo pipefail

SOURCE_ROOT="$(cd "$(dirname "$0")/../.."; pwd)"
TEST_ROOT="$(mktemp -d)"
trap 'rm -rf "${TEST_ROOT}"' EXIT

# shellcheck source=deploy_main_lib.sh
source "${SOURCE_ROOT}/scripts/cloud/deploy_main_lib.sh"

grep -Fq "export PATH='/snap/go/current/bin:" "${SOURCE_ROOT}/scripts/cloud/deploy_main.sh" || {
  echo "FAIL: root-managed wrapper cannot find the production Go toolchain" >&2
  exit 1
}
echo "PASS: root-managed wrapper includes the production Go toolchain"

grep -Fq 'FRIEND_REQUEST_LIMITS_CONFIG="${POLICY_DIR}/friend_request_limits.yaml"' \
  "${SOURCE_ROOT}/scripts/cloud/install_main_deployer.sh" || {
  echo "FAIL: installer does not manage the stable friend-request limit config" >&2
  exit 1
}
grep -Fq 'elif [[ -f "${LEGACY_FRIEND_REQUEST_LIMITS_CONFIG}" ]]' \
  "${SOURCE_ROOT}/scripts/cloud/install_main_deployer.sh" || {
  echo "FAIL: installer does not migrate the legacy friend-request limit config" >&2
  exit 1
}
echo "PASS: installer preserves a stable friend-request limit config"

# Run the real durable receipt helper against temporary state; never systemd.
deploy_main_annotation_tool() {
  python3 "${SOURCE_ROOT}/scripts/cloud/release_annotations.py" "$@"
}
bash "$SOURCE_ROOT/tests/deployment/test_readiness.sh"
bash "$SOURCE_ROOT/tests/deployment/test_api_only.sh"

declare -f deploy_main_prepare_source | \
  grep -Fq 'deploy_main_git_as_user "${deploy_user}" "${deploy_home}"' || {
    echo "FAIL: source export bypasses the unprivileged deployment user" >&2
    exit 1
  }
echo "PASS: source export uses the unprivileged deployment user"

REMOTE="${TEST_ROOT}/remote.git"
REPO="${TEST_ROOT}/prod"
LOCK="${TEST_ROOT}/deploy.lock"
TRACE="${TEST_ROOT}/trace"
TEST_BIN="${TEST_ROOT}/bin"
STATE_DIR="${TEST_ROOT}/state"
RUNTIME_ENV="${TEST_ROOT}/runtime.env"
printf 'APP_ENV=test\n' > "${RUNTIME_ENV}"

UNITS="$TEST_ROOT/units"
systemctl() {
  case "$1" in
    restart) echo "restart $2" >> "$UNITS" ;;
    show) echo 42 ;;
    is-active|start) return 0 ;;
    *) return 1 ;;
  esac
}
deploy_main_etcd() { [[ "$2 $3" == "endpoint health" && ! -e "$TEST_ROOT/fail-etcd" ]]; }
deploy_main_process_matches() {
  local link="$STATE_DIR/current"
  if [[ "$2" == */bin/api && -L "$STATE_DIR/api-current" ]]; then link="$STATE_DIR/api-current"; fi
  [[ "$1" == 42 && "$2" -ef "$link/bin/${2##*/}" ]]
}
deploy_main_ready() {
  if [[ -e "$TEST_ROOT/delay-$2" ]]; then
    rm "$TEST_ROOT/delay-$2"
    echo "starting $2" >> "$UNITS"
    return 1
  fi
  if [[ -e "$TEST_ROOT/fail-$2" && "$1" != "$OLD" && "$1" != "$OLD_API" ]]; then
    echo "timeout $2" >> "$UNITS"
    SECONDS=$((SECONDS+31))
    return 1
  fi
  echo "ready $2" >> "$UNITS"
}
sleep() { :; }
deploy_main_api_only() {
  echo "api-only $3" >> "$TRACE"
}


# macOS does not ship flock; the production unit uses the system flock binary.
mkdir -p "${TEST_BIN}"
cat > "${TEST_BIN}/flock" <<'EOF'
#!/bin/bash
[[ ! -f "${FLOCK_FAIL_FILE}" ]]
EOF
chmod +x "${TEST_BIN}/flock"
export PATH="${TEST_BIN}:${PATH}"
export FLOCK_FAIL_FILE="${TEST_ROOT}/flock-fail"

if "${SOURCE_ROOT}/scripts/cloud/deploy_main.sh" >/dev/null 2>&1; then
  echo "FAIL: uninstalled source template was executable" >&2
  exit 1
fi
echo "PASS: only the rendered root-managed wrapper can deploy"

git init --bare -q "${REMOTE}"
git init -q -b main "${REPO}"
git -C "${REPO}" config user.email test@example.com
git -C "${REPO}" config user.name test
git -C "${REPO}" remote add origin "${REMOTE}"
mkdir -p "${REPO}/scripts/common" "${REPO}/scripts/cloud"

write_fixture_scripts() {
  mkdir -p "${REPO}/scripts/common" "${REPO}/scripts/cloud"
  cp "$SOURCE_ROOT/scripts/cloud/services.sh" "$REPO/scripts/cloud/"
  cat > "${REPO}/scripts/common/build.sh" <<EOF
#!/bin/bash
echo build >> "${TRACE}"
if [[ -f "${TEST_ROOT}/fail-build" ]]; then
  exit 1
fi
BUILD_ROOT="\$(cd "\$(dirname "\$0")/../.."; pwd)"
mkdir -p "\${BUILD_ROOT}/build"
for binary in profile item sort feed pm auth notification api ws pipeline cron; do
  printf '#!/bin/bash\n' > "\${BUILD_ROOT}/build/\${binary}"
  chmod +x "\${BUILD_ROOT}/build/\${binary}"
done
EOF
  cat > "${REPO}/scripts/common/migrate_up.sh" <<EOF
#!/bin/bash
SOURCE_ROOT="\$(cd "\$(dirname "\$0")/../.."; pwd)"
source "\${SOURCE_ROOT}/.env"
echo migrate >> "${TRACE}"
EOF
  cat > "${REPO}/scripts/cloud/restart_all_services.sh" <<EOF
#!/bin/bash
echo restart >> "${TRACE}"
EOF
  cat > "${REPO}/scripts/cloud/check_services.sh" <<EOF
#!/bin/bash
SOURCE_ROOT="\$(cd "\$(dirname "\$0")/../.."; pwd)"
source "\${SOURCE_ROOT}/.env"
echo health >> "${TRACE}"
[[ ! -f "${TEST_ROOT}/fail-health" ]]
EOF
}

write_fixture_scripts
printf 'build/\n.env\n' > "${REPO}/.gitignore"
git -C "${REPO}" add .
git -C "${REPO}" commit -qm initial
FIRST_SHA="$(git -C "${REPO}" rev-parse HEAD)"
git -C "${REPO}" push -qu origin main

echo second > "${REPO}/version"
git -C "${REPO}" add version
git -C "${REPO}" commit -qm second
LATEST_SHA="$(git -C "${REPO}" rev-parse HEAD)"
git -C "${REPO}" push -qu origin main

run_success() {
  : > "${TRACE}"
  : > "$UNITS"
  deploy_main_run "${REPO}" "${LOCK}" "" "" "${REMOTE}" "${STATE_DIR}" "${RUNTIME_ENV}" "$@"
}

# The installer always provides an initial known-good bundle.
bootstrap="$STATE_DIR/work/bootstrap"
mkdir -p "$bootstrap/scripts"
cp -R "$REPO/scripts/cloud" "$bootstrap/scripts/"
cp "$RUNTIME_ENV" "$bootstrap/.env"
mkdir -p "$bootstrap/build"
for mod in profile item sort feed pm auth notification api ws pipeline cron; do
  touch "$bootstrap/build/$mod"
  chmod +x "$bootstrap/build/$mod"
done
deploy_main_activate_build "$STATE_DIR" "$(deploy_main_stage_build "$bootstrap" "$STATE_DIR" bootstrap "$bootstrap")"
touch "$TEST_ROOT/delay-profile"
run_success
{
  echo 'restart eigenflux-app@profile'
  echo 'starting profile'
  echo 'ready profile'
  for mod in item sort feed pm auth notification api ws pipeline cron; do
    echo "restart eigenflux-app@$mod"
    echo "ready $mod"
  done
} > "$TEST_ROOT/expected"
diff -u "$TEST_ROOT/expected" "$UNITS"
echo "PASS: only application units restart, each waits for readiness"
[[ "$(cat "${STATE_DIR}/deployed-sha")" == "${LATEST_SHA}" ]]
[[ "$(tr '\n' ' ' < "${TRACE}")" == "build migrate health " ]]
[[ -x "${STATE_DIR}/current/bin/api" ]]
[[ "$(LC_ALL=C ls -ld "$(readlink "${STATE_DIR}/current")" | awk '{print $1}')" == "drwxr-xr-x" ]]
[[ -f "${STATE_DIR}/current/source/scripts/cloud/check_services.sh" ]]
[[ -z "$(find "${STATE_DIR}" -maxdepth 1 -name '.current.*' -print -quit)" ]]
echo "PASS: latest origin/main deployed"

mkdir -p "${STATE_DIR}/releases/orphan-release/bin" "${STATE_DIR}/work/orphan-work"
ln -s "${STATE_DIR}/work/orphan-work" "${STATE_DIR}/releases/orphan-release/source"
run_success
[[ "$(find "${STATE_DIR}/releases" -mindepth 1 -maxdepth 1 -type d | wc -l | tr -d ' ')" -eq 2 ]]
[[ "$(find "${STATE_DIR}/work" -mindepth 1 -maxdepth 1 -type d | wc -l | tr -d ' ')" -eq 2 ]]
[[ -x "${STATE_DIR}/current/bin/api" ]]
[[ -f "${STATE_DIR}/current/source/scripts/cloud/check_services.sh" ]]
echo "PASS: successful deployment retains only two complete release/source bundles"

printf 'touch %q\n' "${TEST_ROOT}/env-pwned" > "${REPO}/.env"
run_success
[[ ! -e "${TEST_ROOT}/env-pwned" ]]
echo "PASS: ignored production .env is never executed as root"

git -C "${REPO}" remote set-url origin "${TEST_ROOT}/untrusted.git"
run_success
[[ "$(cat "${STATE_DIR}/deployed-sha")" == "${LATEST_SHA}" ]]
echo "PASS: mutable origin configuration is ignored"

git clone -q --bare "${REPO}" "${TEST_ROOT}/rewrite.git"
git -C "${REPO}" config "url.${TEST_ROOT}/rewrite.git.insteadOf" "${REMOTE}"
run_success
[[ "$(cat "${STATE_DIR}/deployed-sha")" == "${LATEST_SHA}" ]]
git -C "${REPO}" config --unset-all "url.${TEST_ROOT}/rewrite.git.insteadOf"
echo "PASS: URL rewrite cannot change the trusted main SHA"

echo dirty > "${REPO}/dirty.txt"
if deploy_main_run "${REPO}" "${LOCK}" "" "" "${REMOTE}" "${STATE_DIR}" "${RUNTIME_ENV}" >/dev/null 2>&1; then
  echo "FAIL: dirty worktree was accepted" >&2
  exit 1
fi
rm "${REPO}/dirty.txt"
echo "PASS: dirty worktree rejected"

mkdir -p "${REPO}/build"
printf '#!/bin/bash\n' > "${REPO}/build/obsolete"
chmod +x "${REPO}/build/obsolete"
printf 'MALICIOUS\n' > "${REPO}/build/api"
chmod +x "${REPO}/build/api"
run_success --rollback "${FIRST_SHA}"
[[ "$(cat "${STATE_DIR}/deployed-sha")" == "${FIRST_SHA}" ]]
[[ "$(tr '\n' ' ' < "${TRACE}")" == "build health " ]]
[[ ! -e "${STATE_DIR}/current/bin/obsolete" ]]
! grep -q MALICIOUS "${STATE_DIR}/current/bin/api"
grep -v "starting profile" "$TEST_ROOT/expected" > "$TEST_ROOT/ordered"
diff -u "$TEST_ROOT/ordered" "$UNITS"
echo "PASS: rollback accepts a commit contained in main and skips migrations"

git -C "${REPO}" checkout -q --orphan outside-main
git -C "${REPO}" rm -qrf .
write_fixture_scripts
git -C "${REPO}" add .
git -C "${REPO}" commit -qm outside
OUTSIDE_SHA="$(git -C "${REPO}" rev-parse HEAD)"
git -C "${REPO}" checkout -q --detach "${LATEST_SHA}"
if deploy_main_run "${REPO}" "${LOCK}" "" "" "${REMOTE}" "${STATE_DIR}" "${RUNTIME_ENV}" --rollback "${OUTSIDE_SHA}" >/dev/null 2>&1; then
  echo "FAIL: non-main rollback target was accepted" >&2
  exit 1
fi
echo "PASS: non-main rollback target rejected"

if deploy_main_run "${REPO}" "${LOCK}" "" "" "${REMOTE}" "${STATE_DIR}" "${RUNTIME_ENV}" "${FIRST_SHA}" >/dev/null 2>&1; then
  echo "FAIL: arbitrary deploy target was accepted" >&2
  exit 1
fi
echo "PASS: normal deployment cannot select an arbitrary target"

touch "${FLOCK_FAIL_FILE}"
if deploy_main_run "${REPO}" "${LOCK}" "" "" "${REMOTE}" "${STATE_DIR}" "${RUNTIME_ENV}" >/dev/null 2>&1; then
  echo "FAIL: concurrent deployment lock was ignored" >&2
  exit 1
fi
rm "${FLOCK_FAIL_FILE}"
echo "PASS: concurrent deployment rejected"

touch "${TEST_ROOT}/fail-build"
: > "${TRACE}"
work_count_before="$(find "${STATE_DIR}/work" -mindepth 1 -maxdepth 1 -type d | wc -l | tr -d ' ')"
if deploy_main_run "${REPO}" "${LOCK}" "" "" "${REMOTE}" "${STATE_DIR}" "${RUNTIME_ENV}" >/dev/null 2>&1; then
  echo "FAIL: build failure was accepted" >&2
  exit 1
fi
[[ "$(cat "${TRACE}")" == "build" ]]
[[ "$(find "${STATE_DIR}/work" -mindepth 1 -maxdepth 1 -type d | wc -l | tr -d ' ')" -eq "${work_count_before}" ]]
echo "PASS: build failure stops before migration and restart"

rm "${TEST_ROOT}/fail-build"
OLD=$(readlink "$STATE_DIR/current")
OLD_API="$STATE_DIR/api-releases/standalone"
mkdir -p "$OLD_API/bin"
cp "$OLD/bin/api" "$OLD_API/bin/"
cp -R "$OLD/source/" "$OLD_API/source"
ln -s "$OLD_API" "$STATE_DIR/api-current"

touch "$TEST_ROOT/fail-etcd"
if run_success; then exit 1; fi
[[ ! -s "$TRACE" && ! -s "$UNITS" && "$(readlink "$STATE_DIR/current")" == "$OLD" ]]
rm "$TEST_ROOT/fail-etcd"
echo 'PASS: unhealthy etcd blocks migration and activation'

touch "$TEST_ROOT/fail-item"
if run_success; then exit 1; fi
rm "$TEST_ROOT/fail-item"
[[ "$(readlink "$STATE_DIR/current")" == "$OLD" && "$(readlink "$STATE_DIR/api-current")" == "$OLD_API" ]]
diff -u - "$UNITS" <<'EXPECTED'
restart eigenflux-app@profile
ready profile
restart eigenflux-app@item
timeout item
restart eigenflux-app@profile
ready profile
restart eigenflux-app@item
ready item
EXPECTED
echo 'PASS: timeout restores failed and earlier units only'

# A health failure must not record a successful release.
old_receipt=$(cat "${STATE_DIR}/annotations/state.json")
touch "${TEST_ROOT}/fail-health"
if run_success; then
  echo 'FAIL: health failure reported success' >&2
  exit 1
fi
[[ "$(cat "${STATE_DIR}/annotations/state.json")" == "${old_receipt}" ]]
[[ "$(tail -1 "${TRACE}")" == health ]]
echo 'PASS: failed deployment does not advance annotation receipt'
[[ "$(readlink "$STATE_DIR/current")" == "$OLD" && "$(readlink "$STATE_DIR/api-current")" == "$OLD_API" ]]
[[ "$(<"$STATE_DIR/deployed-sha")" == "$FIRST_SHA" ]]
cat "$TEST_ROOT/ordered" "$TEST_ROOT/ordered" > "$TEST_ROOT/recovered"
diff -u "$TEST_ROOT/recovered" "$UNITS"
rm "$TEST_ROOT/fail-health"
echo 'PASS: final health failure restores both pointers and all attempted units'

run_success
[[ "$(readlink "$STATE_DIR/current")" == "$(readlink "$STATE_DIR/api-current")" ]]
git -C "$REPO" checkout -q main
commit_change() {
  mkdir -p "$REPO/$(dirname "$1")"
  echo change >> "$REPO/$1"
  git -C "$REPO" add -- "$1"
  git -C "$REPO" commit -qm "$1"
  git -C "$REPO" push -q "$REMOTE" main
}
commit_change scripts/cloud/deploy_main_lib.sh
commit_change api/main.go
run_success
[[ "$(<"$TRACE")" == "api-only $(git -C "$REPO" rev-parse HEAD)" && ! -s "$UNITS" ]]
[[ "$(<"$STATE_DIR/deployed-sha")" == "$LATEST_SHA" ]]
echo 'PASS: API changes use the existing isolated API-only deployment'
git -C "$REPO" rev-parse HEAD > "$OLD_API/revision"
deploy_main_activate_build "$STATE_DIR" "$OLD_API" api-current
git -C "$REPO" revert --no-edit HEAD
git -C "$REPO" push -q "$REMOTE" main
run_success
[[ "$(<"$TRACE")" == "api-only $(git -C "$REPO" rev-parse HEAD)" && ! -s "$UNITS" ]]
echo 'PASS: reverting an isolated API deployment also touches only API'
for path in migrations/1.sql rpc/pm/main.go api/dal/shared.go; do
  commit_change "$path"
  commit_change api/main.go
  run_success
  [[ "$(tr '\n' ' ' < "$TRACE")" == "build migrate health " ]]
  diff -u "$TEST_ROOT/ordered" "$UNITS"
done
echo 'PASS: pending migrations, RPC and shared DAL changes require the full rollout'

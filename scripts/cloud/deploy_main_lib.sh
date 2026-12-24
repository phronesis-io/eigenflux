#!/bin/bash

# Shared implementation for the root-owned production deploy wrapper.
# This file is installed under /usr/local/libexec/eigenflux and is not sourced
# from the production checkout.

deploy_main_as_user() {
  local deploy_user=$1
  local deploy_home=$2
  shift 2
  if [[ -n "${deploy_user}" ]]; then
    runuser -u "${deploy_user}" -- env -i \
      HOME="${deploy_home}" USER="${deploy_user}" LOGNAME="${deploy_user}" \
      PATH="${PATH}" TMPDIR="${TMPDIR:-/tmp}" "$@"
  else
    env -i HOME="${HOME:-/}" USER="${USER:-}" LOGNAME="${LOGNAME:-}" \
      PATH="${PATH}" TMPDIR="${TMPDIR:-/tmp}" "$@"
  fi
}

deploy_main_git_as_user() {
  local deploy_user=$1
  local deploy_home=$2
  shift 2
  deploy_main_as_user "${deploy_user}" "${deploy_home}" env \
    GIT_CONFIG_NOSYSTEM=1 \
    GIT_CONFIG_SYSTEM=/dev/null \
    GIT_CONFIG_GLOBAL=/dev/null \
    GIT_NO_REPLACE_OBJECTS=1 \
    GIT_SSH_COMMAND='/usr/bin/ssh -F /dev/null -o HostName=github.com -o User=git -o IdentitiesOnly=yes -o UserKnownHostsFile=/etc/eigenflux/github_known_hosts -o GlobalKnownHostsFile=/dev/null -o StrictHostKeyChecking=yes' \
    git "$@"
}

deploy_main_assert_clean() {
  local project_root=$1
  local phase=$2
  local deploy_user=$3
  local deploy_home=$4
  local dirty

  dirty="$(deploy_main_git_as_user "${deploy_user}" "${deploy_home}" -C "${project_root}" status --porcelain --untracked-files=all)" || return 1
  if [[ -n "${dirty}" ]]; then
    echo "Refusing deployment: production worktree is dirty (${phase})." >&2
    printf '%s\n' "${dirty}" >&2
    return 1
  fi
}

deploy_main_etcd() {
  local source_dir=$1
  shift
  timeout 6 docker compose -f "$source_dir/docker-compose.cloud.yml" exec -T etcd \
    etcdctl --endpoints=http://127.0.0.1:2379 --command-timeout=3s "$@"
}

deploy_main_ready() {
  local release=$1 mod=$2 pid=$3 port=$4 invocation marker service code
  case "$mod" in
    pipeline|cron)
      invocation=$(systemctl show "eigenflux-app@$mod" -p InvocationID --value) || return 1
      [[ -n "$invocation" ]] || return 1
      marker='Pipeline started, waiting for messages'
      if [[ "$mod" == cron ]]; then marker='Cron service started'; fi
      journalctl -q --no-pager -o cat "_SYSTEMD_INVOCATION_ID=$invocation" --grep="$marker" -n 1 |
        grep -F "$marker" >/dev/null
      return $?
      ;;
  esac
  # A listener belonging to a different process cannot satisfy readiness.
  [[ "$port" =~ ^[0-9]+$ ]] || return 1
  ss -H -ltnp "sport = :$port" | grep -F "pid=$pid," >/dev/null || return 1
  case "$mod" in
    api)
      code=$(curl -s --max-time 3 -o /dev/null -w '%{http_code}' \
        "http://127.0.0.1:$port/api/v1/website/stats") && [[ "$code" == 200 ]]
      ;;
    ws)
      code=$(curl -s --max-time 3 --http1.1 -o /dev/null -w '%{http_code}' \
        -H 'Connection: Upgrade' -H 'Upgrade: websocket' -H 'Sec-WebSocket-Version: 13' \
        -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' "http://127.0.0.1:$port/ws/health") &&
        [[ "$code" == 101 ]]
      ;;
    *)
      service=$(printf '%s' "$mod" | awk '{print toupper(substr($0,1,1)) substr($0,2) "Service"}')
      if [[ "$mod" == pm ]]; then service=PMService; fi
      deploy_main_etcd "$release/source" get "kitex/registry-etcd/$service/" --prefix --keys-only |
        grep -E ":$port$" >/dev/null
      ;;
  esac
}

deploy_main_process_matches() {
  [[ "/proc/$1/exe" -ef "$2" ]]
}

deploy_main_restart_unit() {
  local release=$1 mod=$2 unit="eigenflux-app@$2" port pid deadline
  # Load port settings from the immutable bundle in a subshell, as check_services.sh does.
  # shellcheck disable=SC1091
  port=$(source "$release/source/.env" && source "$release/source/scripts/cloud/services.sh" &&
    module_port "$mod") || return 1
  echo "Restarting $unit"
  systemctl is-active --quiet eigenflux-etcd && systemctl restart "$unit" || return 1
  deadline=$((SECONDS + 30))
  while (( SECONDS < deadline )); do
    if systemctl is-active --quiet "$unit" &&
       pid=$(systemctl show "$unit" -p MainPID --value) && [[ "$pid" =~ ^[1-9][0-9]*$ ]] &&
       deploy_main_process_matches "$pid" "$release/bin/$mod" &&
       deploy_main_ready "$release" "$mod" "$pid" "$port"; then
      echo "Ready: $unit"
      return 0
    fi
    sleep 1
  done
  echo "Readiness timeout: $unit" >&2
  return 1
}

deploy_main_stage_build() {
  local project_root=$1
  local state_dir=$2
  local target=$3
  local source_dir=$4
  local binaries=(profile item sort feed pm auth notification api ws pipeline cron)
  local release_dir
  local binary

  mkdir -p "${state_dir}/releases"
  chmod 0755 "${state_dir}" "${state_dir}/releases" || return 1
  release_dir="$(mktemp -d "${state_dir}/releases/${target}.XXXXXX")" || return 1
  mkdir -p "${release_dir}/bin"
  chmod 0755 "${release_dir}" "${release_dir}/bin" || return 1
  for binary in "${binaries[@]}"; do
    [[ -f "${project_root}/build/${binary}" && -x "${project_root}/build/${binary}" ]] || {
      echo "Missing build artifact: build/${binary}" >&2
      return 1
    }
    install -m 0755 "${project_root}/build/${binary}" "${release_dir}/bin/${binary}" || return 1
  done
  ln -s "${source_dir}" "${release_dir}/source" || return 1
  printf '%s\n' "${release_dir}"
}

deploy_main_activate_build() {
  local state_dir=$1
  local release_dir=$2
  local name=${3:-current}
  local next_link="${state_dir}/.$name.$$"

  ln -s "${release_dir}" "${next_link}" || return 1
  if mv --help >/dev/null 2>&1; then
    mv -Tf "${next_link}" "${state_dir}/$name" || return 1
  else
    mv -fh "${next_link}" "${state_dir}/$name" || return 1
  fi
}

deploy_main_release_complete() {
  local release_dir=$1
  local binary
  [[ -d "${release_dir}/bin" && -L "${release_dir}/source" ]] || return 1
  for binary in profile item sort feed pm auth notification api ws pipeline cron; do
    [[ -x "${release_dir}/bin/${binary}" ]] || return 1
  done
}

deploy_main_prune_artifacts() {
  local state_dir=$1
  local retain_count=${2:-2}
  local current_release current_source candidate source_dir path
  local -a keep_releases keep_sources
  local removed_releases=0
  local removed_work=0

  [[ "${retain_count}" =~ ^[1-9][0-9]*$ ]] || {
    echo "Deployment artifact retention must be a positive integer." >&2
    return 1
  }

  state_dir="$(cd "${state_dir}" && pwd -P)" || return 1

  current_release="$(readlink -f "${state_dir}/current")" || return 1
  case "${current_release}" in
    "${state_dir}/releases/"*) ;;
    *)
      echo "Refusing artifact prune: current release is outside ${state_dir}/releases." >&2
      return 1
      ;;
  esac
  deploy_main_release_complete "${current_release}" || {
    echo "Refusing artifact prune: current release is incomplete." >&2
    return 1
  }

  keep_releases=("${current_release}")
  while IFS= read -r candidate; do
    [[ "${candidate}" == "${current_release}" ]] && continue
    deploy_main_release_complete "${candidate}" || continue
    keep_releases+=("${candidate}")
    [[ ${#keep_releases[@]} -ge ${retain_count} ]] && break
  done < <(LC_ALL=C ls -1dt "${state_dir}"/releases/* 2>/dev/null || true)

  keep_sources=()
  for candidate in "${keep_releases[@]}"; do
    source_dir="$(readlink -f "${candidate}/source")" || return 1
    case "${source_dir}" in
      "${state_dir}/work/"*) ;;
      *)
        echo "Refusing artifact prune: release source is outside ${state_dir}/work." >&2
        return 1
        ;;
    esac
    [[ -d "${source_dir}" ]] || {
      echo "Refusing artifact prune: release source is missing: ${source_dir}" >&2
      return 1
    }
    keep_sources+=("${source_dir}")
  done
  current_source="${keep_sources[0]}"

  for path in "${state_dir}"/releases/*; do
    [[ -d "${path}" ]] || continue
    for candidate in "${keep_releases[@]}"; do
      [[ "${path}" == "${candidate}" ]] && continue 2
    done
    rm -rf "${path}" || return 1
    removed_releases=$((removed_releases + 1))
  done

  for path in "${state_dir}"/work/*; do
    [[ -d "${path}" ]] || continue
    for source_dir in "${keep_sources[@]}"; do
      [[ "${path}" == "${source_dir}" ]] && continue 2
    done
    rm -rf "${path}" || return 1
    removed_work=$((removed_work + 1))
  done

  [[ "$(readlink -f "${state_dir}/current")" == "${current_release}" ]]
  [[ "$(readlink -f "${state_dir}/current/source")" == "${current_source}" ]]
  echo "Deployment artifact retention: kept ${#keep_releases[@]} release(s); removed ${removed_releases} release(s) and ${removed_work} work tree(s)."
}

deploy_main_prepare_source() {
  local project_root=$1
  local state_dir=$2
  local target=$3
  local runtime_env=$4
  local deploy_user=$5
  local deploy_home=$6
  local source_dir

  mkdir -p "${state_dir}/work"
  chmod 0755 "${state_dir}" "${state_dir}/work" || return 1
  source_dir="$(mktemp -d "${state_dir}/work/${target}.XXXXXX")" || return 1
  chmod 0755 "${source_dir}" || return 1
  deploy_main_git_as_user "${deploy_user}" "${deploy_home}" \
    -C "${project_root}" archive "${target}" | \
    tar -x -C "${source_dir}" || return 1
  [[ -f "${runtime_env}" ]] || {
    echo "Root-managed runtime environment is missing: ${runtime_env}" >&2
    return 1
  }
  install -m 0600 "${runtime_env}" "${source_dir}/.env" || return 1
  printf '%s\n' "${source_dir}"
}

# API releases have their own source and pointer: changing the shared current
# bundle would also change relative resources for still-running RPC services.
deploy_main_api_matches() {
  local pid
  pid="$(systemctl show eigenflux-app@api -p MainPID --value)" || return 1
  [[ "${pid}" =~ ^[1-9][0-9]*$ ]] || return 1
  cmp -s "/proc/${pid}/exe" "$1/bin/api"
}

deploy_main_api_only() {
  local source_dir=$1 state_dir=$2 target=$3
  local override_dir=${4:-/etc/systemd/system/eigenflux-app@api.service.d}
  # systemd sorts template and instance drop-ins together by filename.
  # This must sort after the shared deployer.conf.
  local override_file=${override_dir}/zz-api-only.conf
  local release_dir old_link="" had_override=0
  mkdir -p "${state_dir}/api-releases" || return 1
  release_dir="$(mktemp -d "${state_dir}/api-releases/${target}.XXXXXX")" || return 1
  chmod 0755 "${release_dir}" || return 1
  mv "${source_dir}" "${release_dir}/source" || return 1
  mkdir -p "${release_dir}/bin" || return 1
  (cd "${release_dir}/source" && go build -o "${release_dir}/bin/api" ./api) || return 1
  printf '%s\n' "${target}" > "${release_dir}/revision" || return 1
  # Require a healthy old API before changing its unit or executable.
  systemctl is-active --quiet eigenflux-app@api || return 1
  curl --max-time 10 -fsS http://127.0.0.1:8080/api/v1/website/stats >/dev/null || return 1
  if [[ -e "${override_file}" ]]; then
    had_override=1
    cp -p "${override_file}" "${release_dir}/previous-override" || return 1
  fi
  if [[ -L "${state_dir}/api-current" ]]; then
    old_link="$(readlink "${state_dir}/api-current")"
  elif [[ -e "${state_dir}/api-current" ]]; then
    echo "Refusing non-symlink api-current" >&2
    return 1
  fi
  mkdir -p "${override_dir}" || return 1
  printf '[Service]\nWorkingDirectory=%s/api-current/source\nExecStartPre=\nExecStart=\nExecStartPre=/usr/bin/test -x %s/api-current/bin/api\nExecStart=%s/api-current/bin/api\n' \
    "${state_dir}" "${state_dir}" "${state_dir}" > "${release_dir}/override" || return 1
  if install -m 0644 "${release_dir}/override" "${override_file}" &&
    deploy_main_activate_build "$state_dir" "$release_dir" api-current &&
    systemctl daemon-reload &&
    bash "${release_dir}/source/scripts/cloud/restart.sh" api &&
    curl --retry 15 --retry-delay 1 --retry-connrefused --max-time 3 -fsS \
      http://127.0.0.1:8080/api/v1/website/stats >/dev/null &&
    deploy_main_api_matches "${release_dir}"; then
    printf '%s\n' "${target}" > "${state_dir}/api-deployed-sha"
    deploy_main_record_annotations "${release_dir}/source" "${state_dir}" "${target}" api
    echo "API-only deployment completed: ${target}; other services and migrations unchanged"
    return 0
  fi
  echo "API health check failed; restoring previous API configuration" >&2
  if [[ "${had_override}" == 1 ]]; then
    install -m 0644 "${release_dir}/previous-override" "${override_file}" || return 1
  else
    rm -f "${override_file}" || return 1
  fi
  if [[ -n "${old_link}" ]]; then
    deploy_main_activate_build "$state_dir" "$old_link" api-current || return 1
  elif [[ "$(readlink "$state_dir/api-current")" == "$release_dir" ]]; then
    unlink "$state_dir/api-current" || return 1
  fi
  if ! systemctl daemon-reload || ! deploy_main_restart_unit "${old_link:-$state_dir/current}" api; then
    echo "ERROR: failed to restore API readiness" >&2
  fi
  return 1
}

# The installed root-owned helper is independent of the release being rolled back.
deploy_main_annotation_tool() {
  python3 /usr/local/libexec/eigenflux/release_annotations.py "$@"
}

deploy_main_record_annotations() {
  local source_dir=$1 state_dir=$2 target=$3 scope=$4
  if ! deploy_main_annotation_tool --state-dir "${state_dir}/annotations" record \
    --manifest "${source_dir}/deploy/release-events.json" --scope "${scope}" --commit "${target}"; then
    echo "WARNING: healthy deployment annotation receipt failed; operator repair required for ${target}." >&2
    return 0
  fi
  # An inactive/misconfigured worker does not roll back healthy application code.
  systemctl start --no-block eigenflux-release-annotations.service || \
    echo "WARNING: release annotation writer unavailable; durable events await the retry timer." >&2
}

# Compare the entire outstanding diff to the active full release. A previous
# API-only release must never hide a pending migration or shared service change.
deploy_main_only_api_changed() {
  local root=$1 state=$2 target=$3 user=$4 home=$5 base paths file api_base
  [[ -s "$state/deployed-sha" ]] || return 1
  base=$(<"$state/deployed-sha")
  [[ "$base" =~ ^[0-9a-f]{40}$ && "$(readlink "$state/current")" == "$state/releases/$base."* ]] || return 1
  deploy_main_git_as_user "$user" "$home" -C "$root" merge-base --is-ancestor "$base" "$target" || return 1
  paths=$(deploy_main_git_as_user "$user" "$home" -C "$root" diff --no-renames --name-only "$base" "$target") || return 1
  while IFS= read -r file; do
    case "$file" in
      api/dal/*) return 1 ;; # shared with pipeline and cron
      api/*|"") ;;
      scripts/cloud/deploy_main_lib.sh|scripts/cloud/test_deploy_main.sh|scripts/cloud/DEPLOYMENT_POLICY.md|\
      scripts/cloud/test_release_api_hook.sh|tests/deployment/test_readiness.sh|tests/deployment/test_api_only.sh|\
      docs/cloud_deployment.md|deploy/release-events.json) ;;
      *) return 1 ;;
    esac
  done <<< "$paths"
  # Reverting an isolated API change can leave no API diff against the full bundle.
  api_base=$base
  if [[ -s "$state/api-current/revision" ]]; then api_base=$(<"$state/api-current/revision"); fi
  [[ "$api_base" =~ ^[0-9a-f]{40}$ ]] || return 1
  paths=$(deploy_main_git_as_user "$user" "$home" -C "$root" diff --no-renames --name-only "$api_base" "$target" -- api/) || return 1
  [[ -n "$paths" ]]
}

deploy_main_rollout() {
  local state=$1 release=$2 target=$3 root=$4 user=$5 home=$6
  local old old_api="" mod bundle failed=0
  local -a attempted=()
  old=$(readlink "$state/current") || return 1
  deploy_main_release_complete "$old" || return 1
  if [[ -L "$state/api-current" ]]; then
    old_api=$(readlink "$state/api-current") || return 1
    [[ -x "$old_api/bin/api" && -d "$old_api/source" ]] || return 1
  elif [[ -e "$state/api-current" ]]; then
    return 1
  fi

  deploy_main_activate_build "$state" "$release" || return 1
  if [[ -n "$old_api" ]] && ! deploy_main_activate_build "$state" "$release" api-current; then
    deploy_main_activate_build "$state" "$old" || echo "ERROR: failed to restore current" >&2
    return 1
  fi
  for mod in profile item sort feed pm auth notification api ws pipeline cron; do
    # Even a failed restart may have stopped the previous process.
    attempted+=("$mod")
    if ! deploy_main_restart_unit "$release" "$mod"; then
      failed=1
      break
    fi
  done
  if [[ "$failed" == 0 ]] && bash "$release/source/scripts/cloud/check_services.sh" &&
     deploy_main_assert_clean "$root" "after deployment" "$user" "$home" &&
     printf '%s\n' "$target" > "$state/.deployed-sha.$$" &&
     mv -f "$state/.deployed-sha.$$" "$state/deployed-sha"; then
    return 0
  fi

  echo "Rollout failed; restoring previous application releases. Migrations are unchanged." >&2
  deploy_main_activate_build "$state" "$old" || return 1
  if [[ -n "$old_api" ]]; then
    deploy_main_activate_build "$state" "$old_api" api-current || return 1
  fi
  for mod in "${attempted[@]}"; do
    bundle=$old
    if [[ "$mod" == api && -n "$old_api" ]]; then bundle=$old_api; fi
    deploy_main_restart_unit "$bundle" "$mod" || echo "ERROR: failed to restore $mod" >&2
  done
  return 1
}

deploy_main_run() {
  local project_root=$1
  local lock_file=$2
  local deploy_user=$3
  local deploy_home=$4
  local official_remote=$5
  local state_dir=$6
  local runtime_env=$7
  shift 7

  local mode="latest"
  local requested_sha=""
  case "${1:-}" in
    "") ;;
    --api-only)
      [[ $# -eq 1 ]] || return 2
      mode="api-only"
      ;;
    --rollback)
      mode="rollback"
      requested_sha="${2:-}"
      [[ $# -eq 2 ]] || {
        echo "Usage: eigenflux-deploy-main [--rollback <main-commit-sha>]" >&2
        return 2
      }
      [[ "${requested_sha}" =~ ^[0-9a-fA-F]{40}$ ]] || {
        echo "Rollback requires a full 40-character commit SHA." >&2
        return 2
      }
      ;;
    *)
      echo "Usage: eigenflux-deploy-main [--rollback <main-commit-sha>]" >&2
      return 2
      ;;
  esac

  deploy_main_git_as_user "${deploy_user}" "${deploy_home}" -C "${project_root}" rev-parse --is-inside-work-tree >/dev/null 2>&1 || {
    echo "Production repository not found: ${project_root}" >&2
    return 1
  }

  exec 9>"${lock_file}"
  flock -n 9 || {
    echo "Another EigenFlux deployment is already running." >&2
    return 1
  }

  deploy_main_assert_clean "${project_root}" "before fetch" "${deploy_user}" "${deploy_home}" || return 1
  local remote_line origin_main target
  remote_line="$(deploy_main_git_as_user "${deploy_user}" "${deploy_home}" ls-remote \
    "${official_remote}" refs/heads/main)" || return 1
  origin_main="${remote_line%%[[:space:]]*}"
  [[ "${origin_main}" =~ ^[0-9a-f]{40}$ ]] || {
    echo "Official main did not resolve to one full commit SHA." >&2
    return 1
  }
  deploy_main_git_as_user "${deploy_user}" "${deploy_home}" -C "${project_root}" fetch --no-tags \
    "${official_remote}" "${origin_main}" || return 1
  deploy_main_git_as_user "${deploy_user}" "${deploy_home}" -C "${project_root}" cat-file -e "${origin_main}^{commit}" || return 1

  target="${origin_main}"

  if [[ "${mode}" == "rollback" ]]; then
    deploy_main_git_as_user "${deploy_user}" "${deploy_home}" -C "${project_root}" fetch --no-tags \
      "${official_remote}" "${requested_sha}" || return 1
    target="$(deploy_main_git_as_user "${deploy_user}" "${deploy_home}" -C "${project_root}" rev-parse --verify "${requested_sha}^{commit}")" || return 1
    deploy_main_git_as_user "${deploy_user}" "${deploy_home}" -C "${project_root}" merge-base --is-ancestor "${target}" "${origin_main}" || {
      echo "Refusing rollback: ${target} is not contained in origin/main." >&2
      return 1
    }
  fi

  if [[ "$mode" == latest ]] && cmp -s "$runtime_env" "$state_dir/current/source/.env" &&
     deploy_main_only_api_changed "$project_root" "$state_dir" "$target" "$deploy_user" "$deploy_home"; then
    mode="api-only"
  fi
  echo "Deploying ${target} from origin/main (${mode})."
  local source_dir release_dir
  source_dir="$(deploy_main_prepare_source "${project_root}" "${state_dir}" "${target}" \
    "${runtime_env}" "${deploy_user}" "${deploy_home}")" || return 1
  deploy_main_annotation_tool --state-dir "${state_dir}/annotations" validate \
    --manifest "${source_dir}/deploy/release-events.json" || return 1
  # etcd is shared with Commission. Never restart it as part of a code rollout.
  if ! systemctl is-active --quiet eigenflux-etcd || ! deploy_main_etcd "$source_dir" endpoint health; then
    echo "Shared etcd is unhealthy; refusing deployment." >&2
    return 1
  fi
  if [[ "${mode}" == "api-only" ]]; then
    deploy_main_assert_clean "${project_root}" "before API build" "${deploy_user}" "${deploy_home}" || return 1
    deploy_main_api_only "${source_dir}" "${state_dir}" "${target}" || return 1
    deploy_main_assert_clean "${project_root}" "after API deployment" "${deploy_user}" "${deploy_home}"
    return $?
  fi
  if ! bash "${source_dir}/scripts/common/build.sh"; then
    rm -rf "${source_dir}"
    return 1
  fi
  release_dir="$(deploy_main_stage_build "${source_dir}" "${state_dir}" "${target}" "${source_dir}")" || return 1

  # Recheck after the potentially long build, before migrations or a pointer switch.
  deploy_main_etcd "$source_dir" endpoint health || return 1
  if [[ "${mode}" == "latest" ]]; then
    bash "${source_dir}/scripts/common/migrate_up.sh" || return 1
  else
    echo "Rollback mode: database migrations are intentionally unchanged."
  fi

  deploy_main_assert_clean "${project_root}" "before restart" "${deploy_user}" "${deploy_home}" || return 1
  deploy_main_rollout "$state_dir" "$release_dir" "$target" "$project_root" "$deploy_user" "$deploy_home" || return 1
  deploy_main_record_annotations "${source_dir}" "${state_dir}" "${target}" full
  deploy_main_prune_artifacts "${state_dir}" 2 || return 1

  echo "EigenFlux deployment completed: ${target}"
}

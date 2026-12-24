#!/usr/bin/env bash
set -euo pipefail
repo=$(cd "$(dirname "$0")/../.." && pwd)
source "$repo/scripts/cloud/deploy_main_lib.sh"

# Exercise the real readiness checks without contacting systemd, Docker or HTTP.
ss() {
  [[ "$*" == *"sport = :$fixture_port" ]] || return 1
  printf 'LISTEN 0 4096 *:%s *:* users:(("fixture",pid=%s,fd=8))\n' "$fixture_port" "$fixture_pid"
}
deploy_main_etcd() {
  [[ "$*" == "/release/source get kitex/registry-etcd/$fixture_service/ --prefix --keys-only" ]] || return 1
  printf 'kitex/registry-etcd/%s/127.0.0.1:%s\n\n' "$fixture_service" "$registered_port"
}
curl() {
  [[ "$*" == *'%{http_code}'* ]] || return 1
  case "$*" in
    *":$fixture_port/api/v1/website/stats"*) ;;
    *":$fixture_port/ws/health"*)
      [[ "$*" == *'Upgrade: websocket'* && "$*" == *'Sec-WebSocket-Key:'* ]] || return 1 ;;
    *) return 1 ;;
  esac
  printf '%s' "$http_status"
}
fixture_invocation=0123456789abcdef0123456789abcdef
systemctl() {
  [[ "$*" == "show eigenflux-app@$fixture_module "* && "$*" == *InvocationID* ]] || return 1
  echo "$fixture_invocation"
}
journalctl() {
  [[ "$*" == *"_SYSTEMD_INVOCATION_ID=$fixture_invocation"* ]] || return 1
  printf '{"level":"INFO","msg":"%s"}\n' "$startup_log"
}

expect() {
  local result=blocked
  local fixture_module=$2 fixture_port=$3
  if deploy_main_ready /release "$2" 42 "$3"; then result=ready; fi
  [[ "$result" == "$1" ]] || { echo "FAIL: $2 expected $1, got $result at line ${BASH_LINENO[0]}" >&2; exit 1; }
}

fixture_pid=42
fixture_service=PMService
registered_port=8885
expect ready pm 8885
registered_port=18885
expect blocked pm 8885
fixture_service=ProfileService
registered_port=8881
expect ready profile 8881
fixture_pid=421
expect blocked profile 8881

fixture_pid=42
http_status=200
expect ready api 8080
expect blocked ws 8088
http_status=101
expect ready ws 8088
http_status=503
expect blocked api 8080

startup_log='Pipeline started, waiting for messages...'
expect ready pipeline ''
expect blocked cron ''
startup_log='Cron service started'
expect ready cron ''
expect blocked pipeline ''
fixture_invocation=''
expect blocked cron ''
echo 'PASS: RPC registration, listener ownership, HTTP, WebSocket and worker readiness'

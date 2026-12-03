#!/usr/bin/env bash
set -euo pipefail

source_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
program_dir=/opt/loom
config_dir=/etc/loom
data_dir=/var/lib/loom
service=loom.service
unit_path="/etc/systemd/system/$service"
env_file="$config_dir/server.env"
binary="$program_dir/loom-server"
previous="$program_dir/.loom-server.previous"
marker="$program_dir/.loom-systemd-install"
health=http://127.0.0.1:18080/health
stage=

fail() {
  printf 'Loom Server: %s\n' "$*" >&2
  exit 1
}

usage() {
  printf '%s\n' 'Usage: sudo bash deploy.sh [install|start|stop|status|uninstall]'
}

assert_layout() {
  local fragment
  for path in "$program_dir" "$config_dir" "$data_dir" "$unit_path" "$binary" "$marker" "$previous"; do
    [[ ! -L "$path" ]] || fail "Unexpected symbolic link: $path"
  done
  fragment=$(systemctl show -p FragmentPath --value "$service" 2>/dev/null || true)
  [[ -z "$fragment" || "$fragment" == "$unit_path" ]] ||
    fail "Loom is managed by another unit: $fragment"
}

verify_installed_unit() {
  local hash
  [[ -f "$marker" && -f "$unit_path" ]] || fail 'No installation managed by this script was found.'
  read -r hash < "$marker"
  [[ "$hash" =~ ^[a-f0-9]{64}$ ]] || fail 'Invalid installation record.'
  printf '%s  %s\n' "$hash" "$unit_path" | sha256sum --check --status ||
    fail "The systemd unit has local changes: $unit_path"
}

start_and_check() {
  if systemctl enable --now "$service"; then
    for ((attempt=0; attempt<20; attempt++)); do
      if systemctl is-active --quiet "$service" &&
          curl --noproxy '*' --connect-timeout 1 --max-time 2 -fsS "$health" |
            grep -q '"ok":[[:space:]]*true'; then
        printf 'Loom Server is running: %s\n' "$health"
        return
      fi
      sleep 1
    done
  fi
  systemctl disable --now "$service" || true
  fail 'Startup or health check failed. Inspect journalctl -u loom.service; data and configuration were kept.'
}

install_server() {
  local source_binary="$source_dir/loom-server" source_unit="$source_dir/loom.service"
  [[ -f "$source_binary" && -f "$source_unit" ]] ||
    fail 'Extract the complete Linux systemd release bundle before installing.'
  [[ ! -L "$source_binary" && ! -L "$source_unit" ]] || fail 'The bundle contains unexpected symbolic links.'
  case "$(uname -m)" in
    x86_64|aarch64|arm64) ;;
    *) fail 'Loom Server systemd packages support Linux x86-64 and ARM64.' ;;
  esac
  "$source_binary" -h >/dev/null 2>&1 || fail 'The server binary is invalid or for a different architecture.'

  if [[ -e "$marker" ]]; then
    verify_installed_unit
  elif [[ -e "$unit_path" ]]; then
    cmp -s "$unit_path" "$source_unit" ||
      fail "An existing custom unit was found at $unit_path. Use the manual upgrade instructions."
  elif [[ -e "$binary" ]]; then
    fail "An existing binary was found at $binary without an identifiable systemd unit."
  fi
  [[ -z "$(systemctl show -p DropInPaths --value "$service" 2>/dev/null || true)" ]] ||
    fail 'A local systemd override was found. Use the manual upgrade instructions.'

  if [[ ! -s "$env_file" && -d "$data_dir" ]] &&
      [[ -n "$(find "$data_dir" -mindepth 1 -maxdepth 1 -print -quit)" ]]; then
    fail "Existing data found without $env_file. Restore the original server secrets before installing."
  fi
  if [[ -e "$env_file" && ! -s "$env_file" ]]; then
    fail "Fill in the existing configuration file: $env_file"
  fi
  if [[ ! -e "$env_file" ]]; then
    command -v openssl >/dev/null || fail 'Install openssl to generate server secrets.'
  fi

  if ! getent passwd loom >/dev/null; then
    getent group loom >/dev/null ||
      groupadd --system loom
    useradd --system --gid loom --home-dir "$data_dir" --shell /usr/sbin/nologin loom
  else
    getent group loom >/dev/null || fail 'The existing loom service user has no loom group.'
  fi
  install -d -m 0755 "$program_dir"
  install -d -m 0700 "$config_dir"
  if [[ ! -d "$data_dir" ]]; then
    install -d -o loom -g loom -m 0700 "$data_dir"
  fi

  if [[ ! -e "$env_file" ]]; then
    local secret pepper
    secret=$(openssl rand -hex 32)
    pepper=$(openssl rand -hex 32)
    (umask 077; set -o noclobber
      printf 'LOOM_SECRET=%s\nLOOM_KEY_PEPPER=%s\n' "$secret" "$pepper" > "$env_file")
  fi

  stage=$(mktemp "$program_dir/.loom-server.new.XXXXXXXX")
  trap '[[ -z "$stage" ]] || rm -f -- "$stage"' EXIT
  install -m 0755 "$source_binary" "$stage"
  if [[ -f "$binary" ]] && ! cmp -s "$binary" "$source_binary"; then
    cp -p -- "$binary" "$previous"
    printf 'Previous executable kept at %s\n' "$previous"
  fi
  if [[ -f "$unit_path" ]]; then systemctl stop "$service"; fi
  mv -fT -- "$stage" "$binary"
  stage=
  install -m 0644 "$source_unit" "$unit_path"
  if [[ -f "$source_dir/loom-server-tui" ]]; then
    install -m 0755 "$source_dir/loom-server-tui" "$program_dir/loom-server-tui"
  fi
  sha256sum "$unit_path" | cut -d ' ' -f1 > "$marker"
  systemctl daemon-reload
  start_and_check
}

main() {
  local action="${1:-install}" command
  if [[ "$action" == -h || "$action" == --help ]]; then usage; return; fi
  [[ "$#" -le 1 ]] || fail 'Supply only one action.'
  case "$action" in install|start|stop|status|uninstall) ;; *) usage; exit 2 ;; esac
  [[ $(uname -s) == Linux ]] || fail 'This installer requires Linux and systemd.'
  [[ "$EUID" -eq 0 ]] || fail 'Run this command with sudo.'
  for command in systemctl flock; do
    command -v "$command" >/dev/null || fail "Missing required command: $command"
  done
  if [[ "$action" == install || "$action" == start ]]; then
    command -v curl >/dev/null || fail 'Missing required command: curl'
  fi

  exec 9>/run/lock/loom-server-deploy.lock
  flock -n 9 || fail 'Another Loom Server deployment operation is running.'
  systemctl show -p Version --value >/dev/null ||
    fail 'Could not connect to the system systemd manager.'
  assert_layout
  case "$action" in
    install) install_server ;;
    start) verify_installed_unit; start_and_check ;;
    stop)
      verify_installed_unit
      systemctl disable --now "$service"
      printf '%s\n' 'Loom Server stopped and disabled at boot. Data and configuration were kept.'
      ;;
    status) systemctl --no-pager status "$service" ;;
    uninstall)
      if [[ ! -e "$marker" && ! -e "$unit_path" && ! -e "$binary" ]]; then
        printf '%s\n' 'Loom Server is already uninstalled.'
        return
      fi
      verify_installed_unit
      systemctl disable --now "$service"
      rm -f -- "$unit_path" "$binary" "$previous" "$program_dir/loom-server-tui" "$marker"
      systemctl daemon-reload
      printf 'Loom Server was uninstalled. Kept %s and %s.\n' "$data_dir" "$config_dir"
      ;;
  esac
}

main "$@"

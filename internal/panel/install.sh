#!/usr/bin/env bash
# Installs the ItWorkedOnStaging agent. Usage: install.sh TOKEN
# Safe to run again with a new token.
set -euo pipefail

main() {
  local token="${1:-}" panel='{{.Panel}}' pin='{{.Pin}}' arch
  [ -n "$token" ] || { echo "Usage: install.sh TOKEN" >&2; exit 2; }
  [ "$(id -u)" = 0 ] || { echo "Run this as root." >&2; exit 1; }
  . /etc/os-release
  case "${ID:-} ${VERSION_ID:-}" in
    "ubuntu 22.04"|"ubuntu 24.04") ;;
    *) echo "Only Ubuntu 22.04 and 24.04 are supported; this is ${PRETTY_NAME:-unknown}." >&2; exit 1 ;;
  esac
  case "$(uname -m)" in
    x86_64) arch=amd64 ;;
    aarch64) arch=arm64 ;;
    *) echo "Unsupported processor: $(uname -m)" >&2; exit 1 ;;
  esac

  local need=()
  command -v git >/dev/null || need+=(git)
  command -v ssh-keygen >/dev/null || need+=(openssh-client)
  command -v xz >/dev/null || need+=(xz-utils)
  if [ "${#need[@]}" -gt 0 ]; then
    echo "Installing ${need[*]}"
    export DEBIAN_FRONTEND=noninteractive
    apt-get update -qq
    apt-get install -y -qq --no-install-recommends ca-certificates "${need[@]}" >/dev/null
  fi

  tmp="$(mktemp -d)" # not local: the trap runs after this function has ended
  trap 'rm -rf "$tmp"' EXIT
  echo "Downloading the agent"
  # The panel's certificate is private, so it is checked by its public key.
  curl -fsSk --pinnedpubkey "sha256//$pin" -o "$tmp/iwos-agent" "https://$panel/agent/$arch"
  install -m 0755 "$tmp/iwos-agent" /usr/local/bin/iwos-agent
  /usr/local/bin/iwos-agent enroll --panel "$panel" --pin "$pin" --token "$token"

  cat > /etc/systemd/system/iwos-agent.service <<'UNIT'
[Unit]
Description=ItWorkedOnStaging agent
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=/usr/local/bin/iwos-agent run
EnvironmentFile=-/etc/default/iwos-agent
Restart=always
RestartSec=3
MemoryHigh=200M
# Apps run in their own units, so stopping the agent never stops them.

[Install]
WantedBy=multi-user.target
UNIT
  systemctl daemon-reload
  systemctl enable --quiet iwos-agent
  systemctl restart iwos-agent
  echo "Done. The server shows up in the panel within a few seconds."
}

# Called on the last line, so a download that is cut short runs nothing.
main "$@"

#!/usr/bin/env bash
# Installs the ItWorkedOnStaging agent. Usage: install.sh TOKEN
# Safe to run again with a new token.
set -euo pipefail

main() {
  local token="${1:-}" panel='{{.Panel}}' pin='{{.Pin}}' arch
  [ -n "$token" ] || { echo "Usage: install.sh TOKEN" >&2; exit 2; }
  [ "$(id -u)" = 0 ] || { echo "Run this as root." >&2; exit 1; }
  [ -d /run/systemd/system ] || { echo "This server doesn't use systemd, which the agent needs." >&2; exit 1; }
  # Other systems than Ubuntu 22.04 and 24.04 can be attached too, but the agent
  # keeps those watch-only. The same goes for servers that already run sites.
  case "$(uname -m)" in
    x86_64) arch=amd64 ;;
    aarch64) arch=arm64 ;;
    *) echo "Unsupported processor: $(uname -m)" >&2; exit 1 ;;
  esac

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
OOMScoreAdjust=-500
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

#!/usr/bin/env bash
# Builds the signed Ubuntu packages on your own Ubuntu 22.04 or 24.04 computer,
# without GitHub Actions. Usage: bash release.sh 1.0.0
# Go and Node are downloaded into a temporary folder; nothing is installed.
set -euo pipefail

go=1.27.5   go_sum=4759eb3a2fe575e774414e1d470f4ba6306dabcd41721064d788ef09836a1476
node=24.24.0 node_sum=e18f625c59096773a08eabc889e41a9b44a265478ca3ad36441b66f8216dde17

stop() { echo "$*" >&2; exit 1; }

main() {
  local version=${1#v} missing=() c sum key pub
  [[ $version =~ ^[0-9]+(\.[0-9]+){1,3}$ ]] || stop "Usage: bash release.sh VERSION, with a number such as 1.0.0"
  [ "$(uname -sm)" = "Linux x86_64" ] || stop "This needs Ubuntu on an ordinary 64-bit Intel or AMD computer."
  for c in curl unzip xz dpkg-deb; do command -v $c >/dev/null || missing+=("$c"); done
  [ ${#missing[@]} = 0 ] || stop "Install what is missing first: sudo apt install -y curl ca-certificates unzip xz-utils"
  cd "$(dirname "$0")"

  tmp=$(mktemp -d)       # not local: the trap runs after this function has ended
  secret=$tmp/secret
  trap 'chmod -R u+w "$tmp" 2>/dev/null; rm -rf "$tmp" "$secret"' EXIT
  export GOPATH=$tmp/gopath GOCACHE=$tmp/gocache GOTOOLCHAIN=local GOFLAGS=-buildvcs=false npm_config_cache=$tmp/npm npm_config_update_notifier=false npm_config_progress=false
  export PATH=$tmp/go/bin:$tmp/node/bin:$PATH

  echo "Downloading Go $go and Node $node"
  get "https://proxy.golang.org/golang.org/toolchain/@v/v0.0.1-go$go.linux-amd64.zip" "$go_sum" "$tmp/go.zip"
  get "https://nodejs.org/dist/v$node/node-v$node-linux-x64.tar.xz" "$node_sum" "$tmp/node.tar.xz"
  unzip -q "$tmp/go.zip" -d "$tmp"
  mv "$tmp/golang.org/toolchain@v0.0.1-go$go.linux-amd64" "$tmp/go"
  chmod -R +x "$tmp/go/bin" "$tmp/go/pkg/tool" # the archive has no such marks
  mkdir "$tmp/node" && tar -xJf "$tmp/node.tar.xz" -C "$tmp/node" --strip-components=1
  rm "$tmp/go.zip" "$tmp/node.tar.xz"

  echo "Building the dashboard"
  (cd web && npm ci --no-fund --no-audit --loglevel=error && npm run build >/dev/null)

  # Asked for only now, so that no npm package ever runs while it is around.
  if [ -z "${IWOS_RELEASE_KEY_FILE:-}" ]; then
    read -rsp "Paste your release key (IWOS_RELEASE_KEY) and press Enter. It stays invisible: " key </dev/tty
    echo
    [ ! -w /dev/shm ] || secret=$(mktemp -d /dev/shm/iwos.XXXXXX) # memory, not the disk
    mkdir -p "$secret"
    (umask 077 && printf '%s\n' "${key//[[:space:]]/}" > "$secret/release.key")
    export IWOS_RELEASE_KEY_FILE=$secret/release.key
  fi
  [ "$(base64 -d < "$IWOS_RELEASE_KEY_FILE" 2>/dev/null | wc -c)" = 32 ] || stop "That isn't a release key. It is the 44 characters that openssl rand -base64 32 printed."

  echo "Building and signing the packages. This takes a few minutes."
  bash build-deb.sh "$version" >/dev/null
  pub=$(bin/iwos-sign public)
  cat <<DONE

Done. The packages are in $PWD/dist:
$(cd dist && ls)

Made with the key whose public half is $pub
(the same for every release; if it ever differs, you used another key).

Publish it, so that every panel gets it with sudo apt update && sudo apt upgrade:
  open https://github.com/iamaaasif/ItWorkedOnStaging/releases/new?tag=v$version&title=$version
  drag every file from that folder into it, and press Publish release.
  With the GitHub CLI instead: gh release create v$version $PWD/dist/* --repo iamaaasif/ItWorkedOnStaging --title $version --notes ""

Install it on this computer:  sudo apt install $PWD/dist/iwos-panel_${version}_amd64.deb
then, the first time:         sudo iwos-panel setup
Or update a panel that runs:  sudo iwos-panel update --file $PWD/dist/iwos-panel_${version}_amd64.deb
DONE
}

get() { # URL SHA256 FILE
  curl -fsSL --retry 3 -o "$3" "$1"
  echo "$2  $3" | sha256sum --check --quiet - || stop "The download of $1 isn't what it should be, so nothing was built."
}

main "$@"

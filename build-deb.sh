#!/bin/bash
# Makes the Ubuntu packages, for amd64 and arm64, in dist/. The UI and the
# release key have to be there already: make deb does all of it.
set -euo pipefail
cd "$(dirname "$0")"
version=${1#v}
[[ $version =~ ^[0-9]+(\.[0-9]+){1,3}$ ]] || { echo "A release needs a version such as 1.2.0, not '$version'" >&2; exit 1; }
bash build-agent.sh "$version"
key=$(bin/iwos-sign public)
rm -rf dist && mkdir dist
bin/iwos-sign sources > dist/iwos-panel.sources # points apt at the releases
umask 022
for arch in amd64 arm64; do
  d=$(mktemp -d)
  chmod 755 "$d"
  mkdir -p "$d"/{DEBIAN,usr/bin,usr/lib/iwos-panel,usr/lib/systemd/system,etc/apt/sources.list.d}
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -ldflags "-s -w -X main.version=$version -X main.releaseKey=$key" -o "$d/usr/bin/iwos-panel" ./cmd/iwos-panel
  for a in amd64 arm64; do
    install -m 755 "bin/iwos-agent-linux-$a" "$d/usr/lib/iwos-panel/"
    install -m 644 "bin/iwos-agent-linux-$a.sig" "$d/usr/lib/iwos-panel/"
  done
  install -m 644 deploy/iwos-panel.service "$d/usr/lib/systemd/system/"
  install -m 644 dist/iwos-panel.sources "$d/etc/apt/sources.list.d/"
  echo /etc/apt/sources.list.d/iwos-panel.sources > "$d/DEBIAN/conffiles"
  install -m 755 deploy/deb/{preinst,postinst,prerm,postrm} "$d/DEBIAN/"
  cat > "$d/DEBIAN/control" <<C
Package: iwos-panel
Version: $version
Architecture: $arch
Maintainer: ItWorkedOnStaging <root@localhost>
Depends: systemd, ca-certificates, tar
Section: admin
Priority: optional
Installed-Size: $(du -sk "$d/usr" | cut -f1)
Description: ItWorkedOnStaging, a panel for many servers
 The dashboard, and the agents it installs on the servers it looks after.
C
  deb=dist/iwos-panel_${version}_$arch.deb
  dpkg-deb --root-owner-group -Zxz --build "$d" "$deb" >/dev/null
  rm -r "$d"
  bin/iwos-sign sign "$version" "panel-$arch" "$deb"
done
bin/iwos-sign apt dist # what apt needs next to the packages
ls -lh dist

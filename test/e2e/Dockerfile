FROM ubuntu:24.04
RUN apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends \
    systemd systemd-sysv dbus curl ca-certificates sudo git openssh-server openssh-client xz-utils nginx >/dev/null \
 && systemctl mask getty.target console-getty.service systemd-logind.service systemd-resolved.service \
 && rm -f /etc/nginx/sites-enabled/default /usr/sbin/policy-rc.d && systemctl enable ssh nginx
STOPSIGNAL SIGRTMIN+3
# Real servers have a shared root mount; systemd needs that for credentials.
CMD ["/bin/sh", "-c", "mount --make-rshared / && exec /sbin/init"]

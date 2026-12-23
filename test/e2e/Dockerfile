ARG UBUNTU=24.04
FROM ubuntu:$UBUNTU
RUN apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends \
    systemd systemd-sysv dbus curl ca-certificates sudo git openssh-server openssh-client xz-utils nginx >/dev/null \
 && systemctl mask getty.target console-getty.service systemd-logind.service systemd-resolved.service \
 && rm -f /etc/nginx/sites-enabled/default /usr/sbin/policy-rc.d && systemctl enable ssh nginx
# Packages the agent installs are downloaded here once, so that tests are quick.
RUN rm -f /etc/apt/apt.conf.d/docker-clean && apt-get install -y -qq --download-only cron mariadb-server redis-server php-fpm php-cli php-mysql \
    php-curl php-gd php-intl php-mbstring php-xml php-zip php-bcmath php-soap php-imagick php-redis composer unzip \
    postfix dovecot-imapd dovecot-lmtpd rspamd fail2ban nftables python3-systemd ufw unattended-upgrades postgresql >/dev/null
# WordPress comes from Ubuntu's own package, laid out the way wordpress.org
# serves it, so the tests need nothing from there.
RUN apt-get install -y -qq --no-install-recommends python3 openssl >/dev/null && mkdir -p /srv/wp /tmp/x && cd /tmp && theme="$(apt-cache depends wordpress | grep -om1 "wordpress-theme-twenty[a-z]*")" && apt-get download -qq wordpress "$theme" >/dev/null \
 && for d in wordpress*.deb; do dpkg-deb -x "$d" x; done \
 && { cp -rL x/usr/share/wordpress x/copy 2>/dev/null || true; } && rm -f x/copy/wp-config.php && mkdir -p x/copy/wp-content/themes \
 && n="${theme#wordpress-theme-}" && t="$(find x -type d -name "$n" | grep -v copy | head -1)" && { [ -d "x/copy/wp-content/themes/$n" ] || cp -rL "$t" x/copy/wp-content/themes/; } \
 && mv x/copy x/wordpress && tar -czf /srv/wp/latest.tar.gz -C x wordpress && sha1sum /srv/wp/latest.tar.gz | cut -d" " -f1 | tr -d "\n" > /srv/wp/latest.tar.gz.sha1 && rm -rf /tmp/*
STOPSIGNAL SIGRTMIN+3
# Real servers have a shared root mount; systemd needs that for credentials.
CMD ["/bin/sh", "-c", "mount --make-rshared / && exec /sbin/init"]

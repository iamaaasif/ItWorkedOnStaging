package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/pki"
	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

const (
	nginxConf = "/etc/nginx/conf.d"
	nginxDir  = "/etc/nginx/iwos" // certificates and password files
)

// --- what a server has installed

func phpBin(v string) string              { return "/usr/bin/php" + v }
func phpService(v string) string          { return "php" + v + "-fpm" }
func poolFile(v, app string) string       { return "/etc/php/" + v + "/fpm/pool.d/iwos-" + app + ".conf" }
func socket(app string) string            { return "/run/php/iwos-" + app + ".sock" }
func exists(p string) bool                { _, err := os.Stat(p); return err == nil }
func (a *Agent) shared(app string) string { return filepath.Join(a.appDir(app), "shared") }

// docroot is the folder the web server shows for a site that isn't a Node app.
func (a *Agent) docroot(s wire.AppSpec) string {
	if s.FromGit() {
		return filepath.Join(a.appDir(s.Name), "current", s.Public)
	}
	return filepath.Join(a.shared(s.Name), "public")
}

func stack() *wire.Stack {
	s := &wire.Stack{Nginx: exists("/usr/sbin/nginx"), MariaDB: exists("/usr/sbin/mariadbd"), Redis: exists("/usr/bin/redis-server"), PHP: []string{}}
	for _, v := range wire.PHPVersions {
		if exists("/usr/sbin/php-fpm" + v) {
			s.PHP = append(s.PHP, v)
		}
	}
	return s
}

func apt(ctx context.Context, line func(string), args ...string) error {
	return stream(ctx, line, "env", append([]string{"DEBIAN_FRONTEND=noninteractive", "NEEDRESTART_MODE=a", "apt-get", "-y", "-q", "-o", "Dpkg::Use-Pty=0", "-o", "DPkg::Lock::Timeout=300"}, args...)...)
}

func aptInstall(ctx context.Context, line func(string), pkgs ...string) error {
	return apt(ctx, line, append([]string{"install", "--no-install-recommends"}, pkgs...)...)
}

// aptHas reports whether the configured package sources offer a package.
func aptHas(ctx context.Context, pkg string) bool {
	out, err := run(ctx, "apt-cache", "policy", pkg)
	return err == nil && strings.Contains(out, "Candidate:") && !strings.Contains(out, "Candidate: (none)")
}

func (a *Agent) installStack(ctx context.Context, want wire.Stack, emit func(any) error) (*wire.Stack, error) {
	if err := want.Validate(); err != nil {
		return nil, err
	}
	unlock, err := a.lock("/system")
	if err != nil {
		return nil, errors.New("another change to this server is still running")
	}
	defer unlock()
	have := stack()
	if want.Nginx || len(want.PHP) > 0 {
		if c, err := findCaddy(ctx); err != nil {
			return nil, err
		} else if c != nil {
			return nil, errCaddyPHP
		}
	}
	if w := otherWeb(listeners(ctx)); w != "" && (want.Nginx || len(want.PHP) > 0) && !have.Nginx {
		return nil, errors.New(w + " already serves the web on this server, and Nginx would fight it for the same ports")
	}
	a.roomyMemory(ctx, emit)
	if err := timed(emit, "Package lists", func(line func(string)) error { return apt(ctx, line, "update") }); err != nil {
		return nil, err
	}
	if want.Nginx && !have.Nginx || len(want.PHP) > 0 && !have.Nginx {
		if err := timed(emit, "Nginx", func(line func(string)) error {
			if err := aptInstall(ctx, line, "nginx", "cron"); err != nil {
				return err
			}
			os.Remove("/etc/nginx/sites-enabled/default") // the welcome page
			_, err := run(ctx, "systemctl", "enable", "--now", "nginx", "cron")
			return err
		}); err != nil {
			return nil, err
		}
	}
	for _, v := range want.PHP {
		if exists("/usr/sbin/php-fpm" + v) {
			continue
		}
		if err := timed(emit, "PHP "+v, func(line func(string)) error { return installPHP(ctx, v, line) }); err != nil {
			return nil, err
		}
	}
	if want.MariaDB && !have.MariaDB {
		if err := timed(emit, "MariaDB", func(line func(string)) error {
			if err := aptInstall(ctx, line, "mariadb-server", "mariadb-client"); err != nil {
				return err
			}
			_, err := run(ctx, "systemctl", "enable", "--now", "mariadb")
			return err
		}); err != nil {
			return nil, err
		}
	}
	if want.Redis && !have.Redis {
		if err := timed(emit, "Redis", func(line func(string)) error {
			if err := aptInstall(ctx, line, "redis-server"); err != nil {
				return err
			}
			_, err := run(ctx, "systemctl", "enable", "--now", "redis-server")
			return err
		}); err != nil {
			return nil, err
		}
	}
	return stack(), nil
}

func installPHP(ctx context.Context, v string, line func(string)) error {
	if !aptHas(ctx, "php"+v+"-fpm") {
		line("Ubuntu doesn't ship PHP " + v + ", so it comes from the ondrej/php package source")
		if err := aptInstall(ctx, line, "software-properties-common", "gnupg"); err != nil {
			return err
		}
		if err := stream(ctx, line, "env", "LC_ALL=C.UTF-8", "add-apt-repository", "-y", "ppa:ondrej/php"); err != nil {
			return err
		}
	}
	pkgs := []string{}
	for _, m := range []string{"fpm", "cli", "mysql", "pgsql", "curl", "gd", "mbstring", "xml", "zip", "intl", "bcmath", "soap", "opcache", "imagick", "redis"} {
		if p := "php" + v + "-" + m; aptHas(ctx, p) { // opcache is built in from 8.5
			pkgs = append(pkgs, p)
		} else if p := "php-" + m; (m == "imagick" || m == "redis") && aptHas(ctx, p) && len(stack().PHP) == 0 {
			pkgs = append(pkgs, p)
		}
	}
	if err := aptInstall(ctx, line, append(pkgs, "composer", "unzip")...); err != nil {
		return err
	}
	_, err := run(ctx, "systemctl", "enable", "--now", phpService(v))
	return err
}

// --- PHP and static apps

// prepareWeb is the part of provisioning that only web server apps need.
func (a *Agent) prepareWeb(ctx context.Context, s wire.AppSpec, uid, gid int) error {
	if c, _ := findCaddy(ctx); c != nil {
		return errCaddyPHP
	}
	if !exists("/usr/sbin/nginx") {
		return errors.New("Nginx isn't installed here yet; add it on the server's page")
	}
	if s.UsesPHP() && !exists("/usr/sbin/php-fpm"+s.PHP) {
		return fmt.Errorf("PHP %s isn't installed here yet; add it on the server's page", s.PHP)
	}
	for _, d := range []string{"public", "logs", "tmp"} {
		p := filepath.Join(a.shared(s.Name), d)
		if err := os.Mkdir(p, 0o750); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		} else if err == nil {
			if err := os.Lchown(p, uid, gid); err != nil {
				return err
			}
		}
	}
	// Nginx reads the files as a member of the app's group.
	_, err := run(ctx, "usermod", "-aG", appUser(s.Name), "www-data")
	return err
}

func phpQuote(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}

func envMap(vars []wire.EnvVar) map[string]string {
	m := map[string]string{}
	for _, v := range vars {
		m[v.Key] = v.Value
	}
	return m
}

func checkEnv(vars []wire.EnvVar) error {
	for _, v := range vars {
		if !wire.ValidEnvKey(v.Key) || strings.ContainsRune(v.Value, 0) {
			return fmt.Errorf("%q isn't a valid variable", v.Key)
		}
	}
	return nil
}

// wpSecrets is the part of a WordPress config that holds secrets. It lives
// outside the site's folder; wp-config.php only loads it.
func wpSecrets(vars []wire.EnvVar, salts string) []byte {
	var b bytes.Buffer
	b.WriteString("<?php\n// Written by iwos-agent from the panel's env vars. Changes here are overwritten.\n")
	def := func(k, v string) { fmt.Fprintf(&b, "defined(%[1]s) || define(%[1]s, %[2]s);\n", phpQuote(k), v) }
	m := envMap(vars)
	host := m["DB_HOST"]
	if p := m["DB_PORT"]; p != "" && p != "3306" && host != "" {
		host += ":" + p
	}
	if host == "127.0.0.1" {
		host = "localhost" // the socket is faster
	}
	def("DB_HOST", phpQuote(host))
	if m["DB_CA"] != "" {
		def("MYSQL_CLIENT_FLAGS", "MYSQLI_CLIENT_SSL | MYSQLI_CLIENT_SSL_VERIFY_SERVER_CERT")
	}
	for _, v := range vars {
		if v.Key == "DB_CA" || v.Key == "DB_HOST" || v.Key == "DB_PORT" || v.Key == "DATABASE_URL" {
			continue
		}
		val := phpQuote(v.Value)
		if v.Value == "true" || v.Value == "false" { // WP_DEBUG and friends
			val = v.Value
		}
		def(v.Key, val)
	}
	def("DISABLE_WP_CRON", "true") // the server's own cron runs it
	b.WriteString(salts)
	return b.Bytes()
}

const wpConfig = `<?php
/**
 * The database login, keys and env vars come from the panel. Add your own
 * settings below; this file is yours.
 */
require %s;

$table_prefix = 'wp_';

if ( ! empty( $_SERVER['HTTP_X_FORWARDED_PROTO'] ) && 'https' === $_SERVER['HTTP_X_FORWARDED_PROTO'] ) {
	$_SERVER['HTTPS'] = 'on';
}
defined( 'DB_CHARSET' ) || define( 'DB_CHARSET', 'utf8mb4' );
defined( 'DB_COLLATE' ) || define( 'DB_COLLATE', '' );
defined( 'ABSPATH' ) || define( 'ABSPATH', __DIR__ . '/' );
require_once ABSPATH . 'wp-settings.php';
`

// dotEnv writes variables the way PHP's dotenv libraries read them.
func dotEnv(vars []wire.EnvVar) []byte {
	var b bytes.Buffer
	for _, v := range vars {
		if !strings.ContainsAny(v.Value, "'\n\r\\") {
			fmt.Fprintf(&b, "%s='%s'\n", v.Key, v.Value)
			continue
		}
		fmt.Fprintf(&b, "%s=\"%s\"\n", v.Key, strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "\r", `\r`, "\n", `\n`).Replace(v.Value))
	}
	return b.Bytes()
}

// publish puts a PHP or static app's settings in place: env vars, PHP pool and
// schedules, and the live release for apps from Git.
func (a *Agent) publish(ctx context.Context, s wire.AppSpec, st *appState, rel string, vars []wire.EnvVar, emit func(any) error) error {
	if err := checkEnv(vars); err != nil {
		return err
	}
	uid, gid, err := ids(s.Name)
	if err != nil {
		return err
	}
	if err := a.prepareWeb(ctx, s, uid, gid); err != nil {
		return err
	}
	app, dir, state := s.Name, a.appDir(s.Name), a.stateDir(s.Name)
	err = timed(emit, "Settings", func(line func(string)) error {
		if ca := envMap(vars)["DB_CA"]; ca != "" {
			sys, _ := os.ReadFile("/etc/ssl/certs/ca-certificates.crt")
			if err := writeAtomic(filepath.Join(state, "ca.pem"), append(sys, []byte("\n"+ca+"\n")...), 0o644, 0, 0); err != nil {
				return err
			}
		} else {
			os.Remove(filepath.Join(state, "ca.pem"))
		}
		switch s.Kind {
		case wire.KindWordPress:
			salts := filepath.Join(state, "wp-salts")
			if !exists(salts) {
				var b strings.Builder
				for _, k := range []string{"AUTH_KEY", "SECURE_AUTH_KEY", "LOGGED_IN_KEY", "NONCE_KEY", "AUTH_SALT", "SECURE_AUTH_SALT", "LOGGED_IN_SALT", "NONCE_SALT"} {
					fmt.Fprintf(&b, "defined('%[1]s') || define('%[1]s', '%[2]s');\n", k, randomHex(32))
				}
				if err := writeAtomic(salts, []byte(b.String()), 0o600, 0, 0); err != nil {
					return err
				}
			}
			if err := writeAtomic(filepath.Join(state, "wp-secrets.php"), wpSecrets(vars, readFile(salts)), 0o640, 0, gid); err != nil {
				return err
			}
			if cfg := filepath.Join(a.docroot(s), "wp-config.php"); !exists(cfg) {
				if err := a.asApp(app, func(f *appFiles) error {
					return f.put("shared/public/wp-config.php", fmt.Appendf(nil, wpConfig, phpQuote(filepath.Join(state, "wp-secrets.php"))), uid, gid)
				}); err != nil {
					return err
				}
			}
		case wire.KindPHP:
			if err := a.asApp(app, func(f *appFiles) error { return f.put("shared/.env", dotEnv(vars), uid, gid) }); err != nil {
				return err
			}
			if rel != "" {
				if err := a.asApp(app, func(f *appFiles) error {
					link := "releases/" + rel + "/.env"
					_ = f.Remove(link)
					return f.Symlink("../../shared/.env", link)
				}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	return timed(emit, "Go live", func(line func(string)) error {
		if rel != "" {
			if err := relink("releases/"+rel, filepath.Join(dir, "current")); err != nil {
				return err
			}
		}
		if s.UsesPHP() {
			if err := a.applyPool(ctx, s); err != nil {
				return err
			}
			if st.PHP != "" && st.PHP != s.PHP { // moved to another version
				os.Remove(poolFile(st.PHP, app))
				_, _ = run(ctx, "systemctl", "reload-or-restart", phpService(st.PHP))
			}
		}
		st.Live, st.Kind, st.PHP, st.BasePort = rel, s.Kind, s.PHP, s.Port
		if s.Node != "" {
			st.Node = s.Node
		}
		if err := a.saveState(app, *st); err != nil {
			return err
		}
		if err := a.applyCron(ctx, s, vars, gid); err != nil {
			line("Warning: the schedules weren't set up: " + err.Error())
		}
		if _, err := run(ctx, "systemctl", "reload-or-restart", "nginx"); err != nil { // picks up the new group
			return err
		}
		if rel != "" {
			line(rel + " is live")
		} else {
			line("Ready")
		}
		return nil
	})
}

func (a *Agent) applyPool(ctx context.Context, s wire.AppSpec) error {
	mem := s.MemoryMB
	if mem < 64 {
		mem = 512
	}
	limit := min(256, mem)
	extra := ""
	if ca := filepath.Join(a.stateDir(s.Name), "ca.pem"); exists(ca) {
		extra = "php_admin_value[openssl.cafile] = " + ca + "\n"
	}
	text := fmt.Sprintf(`; Managed by iwos-agent. Changes here are overwritten.
[iwos-%[1]s]
user = iwos-%[1]s
group = iwos-%[1]s
listen = %[2]s
listen.owner = www-data
listen.group = www-data
listen.mode = 0660
pm = ondemand
pm.max_children = %[3]d
pm.process_idle_timeout = 30s
pm.max_requests = 500
request_terminate_timeout = 300s
catch_workers_output = yes
decorate_workers_output = no
env[HOME] = %[4]s
env[PATH] = /usr/local/bin:/usr/bin:/bin
php_admin_flag[log_errors] = on
php_admin_value[error_log] = %[4]s/logs/php.log
php_flag[display_errors] = off
php_value[memory_limit] = %[5]dM
php_value[upload_max_filesize] = 64M
php_value[post_max_size] = 64M
php_value[max_execution_time] = 120
php_admin_value[upload_tmp_dir] = %[4]s/tmp
php_admin_value[sys_temp_dir] = %[4]s/tmp
php_admin_value[session.save_path] = %[4]s/tmp
%[6]s`, s.Name, socket(s.Name), max(2, mem/limit*2), a.shared(s.Name), limit, extra)
	file := poolFile(s.PHP, s.Name)
	before, readErr := os.ReadFile(file)
	if err := writeAtomic(file, []byte(text), 0o644, 0, 0); err != nil {
		return err
	}
	// Without this, every reload cuts off the pages PHP is still working on, on all sites. New visitors wait meanwhile, so not for long.
	err := writeAtomic("/etc/php/"+s.PHP+"/fpm/pool.d/00-iwos.conf", []byte("; Managed by ItWorkedOnStaging.\n[global]\nprocess_control_timeout = 10s\n"), 0o644, 0, 0)
	if err == nil {
		_, err = run(ctx, "/usr/sbin/php-fpm"+s.PHP, "-t")
	}
	if err == nil {
		_, err = run(ctx, "systemctl", "reload-or-restart", phpService(s.PHP))
	}
	if err != nil {
		if readErr != nil {
			os.Remove(file)
		} else {
			_ = writeAtomic(file, before, 0o644, 0, 0)
		}
		return fmt.Errorf("PHP rejected the change: %w", err)
	}
	return nil
}

func cronFile(app string) string { return "/etc/cron.d/iwos-" + app }

// applyCron writes an app's schedules. The commands sit in a script of their
// own, so cron's own quoting rules don't matter.
func (a *Agent) applyCron(ctx context.Context, s wire.AppSpec, vars []wire.EnvVar, gid int) error {
	jobs := s.Cron
	workdir := filepath.Join(a.appDir(s.Name), "current")
	path := "/usr/local/bin:/usr/bin:/bin"
	if s.Node != "" {
		path = filepath.Join(a.NodeDir, s.Node, "bin") + ":" + path
	}
	if s.Kind == wire.KindWordPress {
		workdir = a.docroot(s)
		jobs = append([]wire.Cron{{When: "*/5 * * * *", Command: a.wp(s) + " cron event run --due-now --quiet"}}, jobs...)
	} else if !s.FromGit() {
		workdir = a.docroot(s)
	}
	script := filepath.Join(a.stateDir(s.Name), "cron.sh")
	if len(jobs) == 0 {
		os.Remove(script)
		if err := os.Remove(cronFile(s.Name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if !exists("/usr/sbin/cron") { // droplets have it, minimal images don't
		if err := aptInstall(ctx, func(string) {}, "cron"); err != nil {
			return err
		}
	}
	env, err := envFile(vars)
	if err != nil {
		return err
	}
	envPath := filepath.Join(a.stateDir(s.Name), "env-cron")
	var sh, tab strings.Builder
	fmt.Fprintf(&sh, "set -a\n. %s\nset +a\nexport HOME=%s PATH=%s NODE_ENV=production\ncd %s || exit 1\ncase \"$1\" in\n", envPath, a.shared(s.Name), path, workdir)
	fmt.Fprintf(&tab, "# Managed by iwos-agent. Changes here are overwritten.\nSHELL=/bin/bash\nMAILTO=\"\"\n")
	for i, c := range jobs {
		fmt.Fprintf(&sh, "%d)\n%s\n;;\n", i, c.Command)
		fmt.Fprintf(&tab, "%s %s /bin/bash %s %d >> %s/cron.log 2>&1\n", c.When, appUser(s.Name), script, i, a.shared(s.Name))
	}
	sh.WriteString("esac\n")
	if err := errors.Join(
		writeAtomic(envPath, env, 0o640, 0, gid),
		writeAtomic(script, []byte(sh.String()), 0o640, 0, gid),
		writeAtomic(cronFile(s.Name), []byte(tab.String()), 0o644, 0, 0)); err != nil {
		return err
	}
	// Cron looks at whole seconds only, so it can miss a change made in the
	// second it last looked. Jobs that are running are left alone by this.
	_, err = run(ctx, "systemctl", "try-restart", "cron")
	return err
}

// asApp runs a change inside an app's folder, confined to it.
func (a *Agent) asApp(app string, fn func(*appFiles) error) error {
	f, err := a.openApp(app)
	if err != nil {
		return err
	}
	defer f.Close()
	return fn(f)
}

// put replaces one file inside the app's folder without following links.
func (f *appFiles) put(p string, b []byte, uid, gid int) error {
	tmp := p + ".iwos-new"
	_ = f.Remove(tmp)
	h, err := f.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return err
	}
	_, err = h.Write(b)
	if err = errors.Join(err, h.Chown(uid, gid), h.Chmod(0o640), h.Close()); err == nil {
		err = f.Rename(tmp, p)
	}
	if err != nil {
		_ = f.Remove(tmp)
	}
	return err
}

// --- WordPress

const (
	wpCLIVersion = "2.12.0"
	wpCLISum     = "ce34ddd838f7351d6759068d09793f26755463b4a4610a5a5c0a97b68220d85c"
)

func (a *Agent) wpCLI() string {
	return filepath.Join(filepath.Dir(a.NodeDir), "wp-cli-"+wpCLIVersion+".phar")
}

// wp is the start of a wp-cli command line for one site.
func (a *Agent) wp(s wire.AppSpec) string {
	cmd := phpBin(s.PHP)
	if ca := filepath.Join(a.stateDir(s.Name), "ca.pem"); exists(ca) {
		cmd += " -d openssl.cafile=" + ca
	}
	return cmd + " " + a.wpCLI() + " --path=" + a.docroot(s)
}

func (a *Agent) ensureWPCLI(ctx context.Context) error {
	if exists(a.wpCLI()) {
		return nil
	}
	b, err := fetch(ctx, "https://github.com/wp-cli/wp-cli/releases/download/v"+wpCLIVersion+"/wp-cli-"+wpCLIVersion+".phar", 32<<20)
	if err != nil {
		return err
	}
	if h := sha256.Sum256(b); hex.EncodeToString(h[:]) != wpCLISum {
		return errors.New("the wp-cli download doesn't match its checksum")
	}
	if err := os.MkdirAll(filepath.Dir(a.wpCLI()), 0o755); err != nil {
		return err
	}
	return writeAtomic(a.wpCLI(), b, 0o755, 0, 0)
}

func fetch(ctx context.Context, url string, limit int64) ([]byte, error) {
	r, err := httpGet(ctx, url)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = errors.New("the download is larger than expected")
	}
	return b, err
}

// setupWordPress installs WordPress into an empty app.
func (a *Agent) setupWordPress(ctx context.Context, w wire.AppSetup, emit func(any) error) error {
	if err := w.Validate(); err != nil {
		return err
	}
	unlock, err := a.lock(w.Spec.Name)
	if err != nil {
		return err
	}
	defer unlock()
	app, root := w.Spec.Name, a.docroot(w.Spec)
	st, err := a.loadState(app)
	if err != nil {
		return err
	}
	uid, gid, err := ids(app)
	if err != nil {
		return err
	}
	if err := a.prepareWeb(ctx, w.Spec, uid, gid); err != nil {
		return err
	}
	err = timed(emit, "Download WordPress", func(line func(string)) error {
		if err := a.ensureWPCLI(ctx); err != nil {
			return err
		}
		if exists(filepath.Join(root, "wp-load.php")) { // an earlier try got this far
			line("The files are already here")
			return nil
		}
		tar := filepath.Join(a.stateDir(app), "wordpress.tar.gz")
		sum, err := fetch(ctx, a.WordPress+"/latest.tar.gz.sha1", 100)
		if err != nil {
			return err
		}
		if _, err := run(ctx, "curl", "-fsSL", "--max-time", "300", "-o", tar, a.WordPress+"/latest.tar.gz"); err != nil {
			return err
		}
		defer os.Remove(tar)
		got, err := run(ctx, "sha1sum", tar)
		if err != nil {
			return err
		}
		if f := strings.Fields(got); len(f) == 0 || f[0] != strings.TrimSpace(string(sum)) {
			return errors.New("the WordPress download doesn't match its checksum")
		}
		if err := errors.Join(os.Chown(tar, 0, gid), os.Chmod(tar, 0o640)); err != nil {
			return err
		}
		return a.sandbox(ctx, app, "unpack", "set -eu\ntar -xzf \"$1\" -C \"$2\" --strip-components=1 --no-same-owner --no-same-permissions\n", root, "", line, nil, tar, root)
	})
	if err != nil {
		return err
	}
	if err := a.publish(ctx, w.Spec, &st, "", w.Env, emit); err != nil {
		return err
	}
	return timed(emit, "Install", func(line func(string)) error {
		pw := filepath.Join(a.stateDir(app), "admin-password")
		if err := writeAtomic(pw, []byte(w.Password+"\n"), 0o600, 0, 0); err != nil {
			return err
		}
		defer os.Remove(pw)
		script := "set -eu\nif " + a.wp(w.Spec) + " core is-installed 2>/dev/null; then echo 'WordPress is already installed in this app'; exit 1; fi\n" + a.wp(w.Spec) + ` core install --url="$1" --title="$2" --admin_user="$3" --admin_email="$4" --skip-email --prompt=admin_password < "$CREDENTIALS_DIRECTORY/password" >/dev/null` +
			"\n" + a.wp(w.Spec) + " rewrite structure '/%postname%/' >/dev/null\n"
		if err := a.sandbox(ctx, app, "install", script, root, "", line, []string{"LoadCredential=password:" + pw}, w.URL, w.Title, w.User, w.Email); err != nil {
			return err
		}
		line("WordPress is installed at " + w.URL)
		return nil
	})
}

// moveWordPress changes a site's address everywhere in its database.
func (a *Agent) moveWordPress(ctx context.Context, s wire.AppSpec, url string, emit func(any) error) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if s.Kind != wire.KindWordPress || !wire.ValidURL(url) {
		return errors.New("only a WordPress site can get a new address this way")
	}
	if err := a.ensureWPCLI(ctx); err != nil {
		return err
	}
	return timed(emit, "Site address", func(line func(string)) error {
		script := "set -eu\nwp() { " + a.wp(s) + ` "$@"; }
old=$(wp option get home --skip-plugins --skip-themes)
[ "$old" != "$1" ] || { echo "Already at $1"; exit 0; }
wp search-replace "$old" "$1" --all-tables-with-prefix --skip-columns=guid --skip-plugins --skip-themes --report-changed-only --format=count
wp option update home "$1" --skip-plugins --skip-themes >/dev/null
wp option update siteurl "$1" --skip-plugins --skip-themes >/dev/null
wp cache flush --skip-plugins --skip-themes >/dev/null || true
echo "Moved from $old to $1"
`
		return a.sandbox(ctx, s.Name, "url", script, a.docroot(s), "", line, nil, url)
	})
}

// --- sites: one hostname each

func siteFile(host string) string { return strings.Replace(host, "*", "_any", 1) }

var siteTmpl = template.Must(template.New("site").Parse(`# Managed by iwos-agent. Changes here are overwritten.
# app: {{.AppName}}
{{define "serve"}}{{if .NoIndex}}    add_header X-Robots-Tag "noindex, nofollow" always;
{{end}}{{if .AuthUser}}    auth_basic "Private";
    auth_basic_user_file {{.Dir}}/{{.File}}.htpasswd;
{{end}}{{if eq .Kind "redirect"}}    location / { return 301 {{.Target}}; }
{{else if .Proxy}}    location / {
        proxy_pass {{.Proxy}};
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $iwos_connection;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $remote_addr;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_read_timeout 300s;
    }
{{else}}    root {{.Root}};
    index {{if .Socket}}index.php {{end}}index.html;
    location ~ /\.(?!well-known) { deny all; }
{{if .WordPress}}    location ~ ^/(wp-config\.php|xmlrpc\.php|readme\.html|license\.txt)$ { deny all; }
    location ~* ^/wp-content/uploads/.*\.php$ { deny all; }
    location = /wp-login.php {
        limit_req zone=iwos_login burst=10 nodelay;
        include fastcgi_params;
        fastcgi_param SCRIPT_FILENAME $realpath_root$fastcgi_script_name;
        fastcgi_pass unix:{{.Socket}};
    }
{{end}}{{if .Socket}}    location / { try_files $uri $uri/ /index.php?$args; }
    location ~ \.php$ {
        try_files $uri =404;
        include fastcgi_params;
        fastcgi_param SCRIPT_FILENAME $realpath_root$fastcgi_script_name;
        fastcgi_param DOCUMENT_ROOT $realpath_root;
        fastcgi_read_timeout 300s;
        fastcgi_pass unix:{{.Socket}};
    }
{{else}}    location / { try_files $uri $uri/ $uri.html /index.html =404; }
{{end}}    location ~* \.(css|js|mjs|jpe?g|png|gif|svg|webp|avif|ico|woff2?)$ {
        try_files $uri {{if .Socket}}/index.php?$args{{else}}=404{{end}};
        expires 7d;
        access_log off;
    }
{{end}}{{end}}server {
    listen 80;
{{if .V6}}    listen [::]:80;
{{end}}    server_name {{.Host}};
{{.RealIP}}{{if .Cert}}    location / { return 301 https://$host$request_uri; }
}
server {
    listen 443 ssl http2;
{{if .V6}}    listen [::]:443 ssl http2;
{{end}}    server_name {{.Host}};
    ssl_certificate {{.Dir}}/{{.File}}.crt;
    ssl_certificate_key {{.Dir}}/{{.File}}.key;
    ssl_protocols TLSv1.2 TLSv1.3;
    ssl_session_cache shared:iwos:10m;
    ssl_session_tickets off;
{{.RealIP}}{{end}}    server_tokens off;
    # With the small default buffers, Nginx 1.18 (Ubuntu 22.04) cuts off longer pages whenever it reloads.
    fastcgi_buffer_size 16k;
    fastcgi_buffers 16 16k;
    proxy_buffer_size 16k;
    proxy_buffers 16 16k;
    client_max_body_size 64m;
    access_log /var/log/nginx/{{.Log}}.access.log;
    error_log /var/log/nginx/{{.Log}}.error.log;
{{template "serve" .}}}
`))

const nginxCommon = `# Managed by iwos-agent.
map $http_upgrade $iwos_connection { default upgrade; '' ''; }
limit_req_zone $binary_remote_addr zone=iwos_login:5m rate=20r/m;
include /etc/nginx/iwos/banned-*.conf;
`

func (a *Agent) renderSite(s wire.Site) ([]byte, error) {
	v := struct {
		wire.Site
		AppName, Dir, File, Target, Proxy, Root, Socket, Log, RealIP string
		WordPress, V6                                                bool
	}{Site: s, V6: exists("/proc/net/if_inet6"), AppName: "-", Dir: nginxDir, File: siteFile(s.Host), Log: "iwos-" + siteFile(s.Host)}
	if s.Proxied {
		v.RealIP = "    include " + nginxDir + "/cloudflare.conf;\n"
	}
	switch s.Kind {
	case "redirect":
		v.Target = strings.TrimSuffix(s.Redirect, "/")
		if s.KeepPath {
			v.Target += "$request_uri"
		} else {
			v.Target = s.Redirect
		}
	case "port":
		v.Proxy = fmt.Sprintf("http://127.0.0.1:%d", s.Port)
	case "app":
		v.AppName, v.Log = s.App.Name, "iwos-app-"+s.App.Name
		if s.App.IsNode() {
			v.Proxy = "http://" + upstream(s.App.Name)
			break
		}
		v.Root = a.docroot(*s.App)
		if s.App.UsesPHP() {
			v.Socket = socket(s.App.Name)
			v.WordPress = s.App.Kind == wire.KindWordPress
		}
	}
	var b bytes.Buffer
	err := siteTmpl.Execute(&b, v)
	return b.Bytes(), err
}

// changeFiles applies a set of file changes and puts every one back if check
// fails, so a bad site can never take the others down. A nil value removes.
func changeFiles(files map[string]fileChange, check func() error) error {
	return changeFilesAs(files, 0, check)
}

// changeFilesAs gives new files to a group. A file that is there keeps its owner.
func changeFilesAs(files map[string]fileChange, group int, check func() error) error {
	type old struct {
		data     []byte
		mode     os.FileMode
		uid, gid int
		gone     bool
	}
	before := map[string]old{}
	undo := func() {
		for p, o := range before {
			if o.gone {
				os.Remove(p)
			} else {
				_ = writeAtomic(p, o.data, o.mode, o.uid, o.gid)
			}
		}
	}
	for p, c := range files {
		o := old{gone: true, gid: group}
		if in, err := os.Stat(p); err == nil {
			b, err := os.ReadFile(p)
			if err != nil {
				undo()
				return err
			}
			uid, gid, _, _ := ownerOf(p)
			o = old{b, in.Mode().Perm(), uid, gid, false}
		}
		before[p] = o
		var err error
		if c.data == nil {
			if err = os.Remove(p); errors.Is(err, os.ErrNotExist) {
				err = nil
			}
		} else {
			err = writeAtomic(p, c.data, c.mode, o.uid, o.gid)
		}
		if err != nil {
			undo()
			return err
		}
	}
	if err := check(); err != nil {
		undo()
		return err
	}
	return nil
}

type fileChange struct {
	data []byte
	mode os.FileMode
}

func reloadNginx(ctx context.Context) error {
	if _, err := run(ctx, "nginx", "-t"); err != nil {
		return fmt.Errorf("nginx rejected the change, so nothing was changed: %w", err)
	}
	old := nginxWorkers()
	if _, err := run(ctx, "systemctl", "reload-or-restart", "nginx"); err != nil {
		return err
	}
	// The old workers go on for a moment. Wait for them to let go, so that
	// whoever is sent here next finds the new setup.
	for range 50 {
		now := nginxWorkers()
		if !slices.ContainsFunc(old, func(p string) bool { return slices.Contains(now, p) }) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return nil
}

// nginxWorkers lists the processes that take new visitors.
func nginxWorkers() (pids []string) {
	l, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, f := range l {
		if strings.TrimRight(readFile(f), "\x00 \n") == "nginx: worker process" {
			pids = append(pids, filepath.Base(filepath.Dir(f)))
		}
	}
	return
}

func (a *Agent) applySite(ctx context.Context, s wire.Site) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if c, err := findCaddy(ctx); err != nil {
		return err
	} else if c != nil {
		a.nginxMu.Lock()
		defer a.nginxMu.Unlock()
		return c.applySite(ctx, a, s)
	}
	if !exists(nginxConf) {
		return errors.New("Nginx isn't installed here yet; add it on the server's page")
	}
	if w := otherWeb(listeners(ctx)); w != "" {
		return errors.New(w + " serves the web on this server, so the panel can't publish sites here")
	}
	conf, err := run(ctx, "nginx", "-T")
	if err == nil {
		for _, f := range nginxSites(conf) {
			if f.Host == s.Host || slices.Contains(f.Aliases, s.Host) {
				return fmt.Errorf("%s is already set up on this server in %s, which the panel didn't write; remove it there first", s.Host, f.Config)
			}
		}
	}
	a.nginxMu.Lock()
	defer a.nginxMu.Unlock()
	if err := os.MkdirAll(nginxDir, 0o755); err != nil {
		return err
	}
	text, err := a.renderSite(s)
	if err != nil {
		return err
	}
	var ranges strings.Builder
	for _, r := range wire.CloudflareRanges {
		ranges.WriteString("set_real_ip_from " + r + ";\n")
	}
	ranges.WriteString("real_ip_header CF-Connecting-IP;\n")
	name := siteFile(s.Host)
	files := map[string]fileChange{
		nginxConf + "/iwos-common.conf":            {[]byte(nginxCommon), 0o644},
		nginxDir + "/cloudflare.conf":              {[]byte(ranges.String()), 0o644},
		nginxConf + "/iwos-site-" + name + ".conf": {text, 0o644},
		nginxDir + "/" + name + ".htpasswd":        {},
	}
	if s.Cert != "" {
		files[nginxDir+"/"+name+".crt"] = fileChange{[]byte(s.Cert), 0o644}
		files[nginxDir+"/"+name+".key"] = fileChange{[]byte(s.Key), 0o600}
	}
	if !reDefaultTLS.MatchString(conf) {
		// Without this, names nobody set up get the first site in the folder.
		v6 := ""
		if exists("/proc/net/if_inet6") {
			v6 = " listen [::]:443 ssl default_server;"
		}
		no := " ssl_reject_handshake on;"
		if !nginxAtLeast(ctx, 1, 19, 4) { // Ubuntu 22.04 has 1.18, which can only hang up after the handshake
			cert, key, err := pki.Nobody()
			if err != nil {
				return err
			}
			files[nginxDir+"/nobody.crt"], files[nginxDir+"/nobody.key"] = fileChange{cert, 0o644}, fileChange{key, 0o600}
			no = " ssl_certificate " + nginxDir + "/nobody.crt; ssl_certificate_key " + nginxDir + "/nobody.key; return 444;"
		}
		files[nginxConf+"/iwos-default.conf"] = fileChange{[]byte("server { listen 443 ssl default_server;" + v6 + no + " }\n"), 0o644}
	}
	if s.AuthUser != "" {
		// Bcrypt hashes; nginx workers, not root, read this file.
		files[nginxDir+"/"+name+".htpasswd"] = fileChange{[]byte(s.AuthUser + ":" + s.AuthHash + "\n"), 0o644}
	}
	if s.Kind == "app" && s.App.IsNode() {
		if up := upstreamFile(s.App.Name); !exists(up) { // not deployed yet
			files[up] = fileChange{upstreamText(s.App.Name, s.App.Port), 0o644}
		}
	}
	if err := changeFiles(files, func() error { return reloadNginx(ctx) }); err != nil {
		return err
	}
	a.refreshGuard(ctx)
	return nil
}

func nginxAtLeast(ctx context.Context, want ...int) bool {
	out, _ := exec.CommandContext(ctx, "nginx", "-v").CombinedOutput()
	m := regexp.MustCompile(`nginx/(\d+)\.(\d+)\.(\d+)`).FindStringSubmatch(string(out))
	if m == nil {
		return false
	}
	have := make([]int, 3)
	for i := range have {
		have[i], _ = strconv.Atoi(m[i+1])
	}
	return slices.Compare(have, want) >= 0
}

var reDefaultTLS = regexp.MustCompile(`listen [^;]*443[^;]*default_server`)

func (a *Agent) removeSite(ctx context.Context, host string) error {
	if !wire.ValidHost(host) {
		return errors.New("that isn't a valid domain name")
	}
	a.nginxMu.Lock()
	defer a.nginxMu.Unlock()
	if exists(caddySite(host)) {
		files := map[string]fileChange{caddySite(host): {}}
		for _, f := range caddyCerts(host) {
			files[f] = fileChange{}
		}
		return changeCaddy(ctx, files)
	}
	if !exists(nginxConf) {
		return nil
	}
	name, files := siteFile(host), map[string]fileChange{}
	files[nginxConf+"/iwos-site-"+name+".conf"] = fileChange{}
	for _, ext := range []string{".crt", ".key", ".htpasswd"} {
		files[nginxDir+"/"+name+ext] = fileChange{}
	}
	return changeFiles(files, func() error { return reloadNginx(ctx) })
}

var siteApp = regexp.MustCompile(`(?m)^# app: ([a-z0-9-]+)$`)

// dropSites removes the sites of an app that is gone for good. Otherwise nginx
// would refuse to start over an upstream that no longer exists.
func (a *Agent) dropSites(ctx context.Context, app string) {
	a.nginxMu.Lock()
	defer a.nginxMu.Unlock()
	if exists(caddyApp(app)) {
		files := map[string]fileChange{caddyApp(app): {}}
		list, _ := filepath.Glob(caddyDir + "/site-*.caddy")
		for _, f := range list {
			if m := siteApp.FindStringSubmatch(readFile(f)); m != nil && m[1] == app {
				files[f] = fileChange{}
			}
		}
		if err := changeCaddy(ctx, files); err != nil {
			a.Log.Error("remove sites", "app", app, "err", err)
		}
	}
	list, _ := filepath.Glob(nginxConf + "/iwos-site-*.conf")
	for _, f := range list {
		if m := siteApp.FindStringSubmatch(readFile(f)); m != nil && m[1] == app {
			os.Remove(f)
		}
	}
	os.Remove(upstreamFile(app))
	if exists("/usr/sbin/nginx") {
		_ = reloadNginx(ctx)
	}
}

func upstream(app string) string     { return "iwos_" + strings.ReplaceAll(app, "-", "_") }
func upstreamFile(app string) string { return nginxConf + "/iwos-app-" + app + ".conf" }
func upstreamText(app string, port int) []byte {
	return fmt.Appendf(nil, "# Managed by iwos-agent.\nupstream %s {\n    server 127.0.0.1:%d;\n    keepalive 16;\n}\n", upstream(app), port)
}

// webLogs follows what the web server and PHP say about an app.
func (a *Agent) webLogs(ctx context.Context, app string, emit func(any) error) error {
	files := []string{"/var/log/nginx/iwos-app-" + app + ".error.log", "/var/log/nginx/iwos-app-" + app + ".access.log"}
	// The app could swap its log for a link to a file only root may read, so
	// tail runs as the app's own user for that one.
	go func() {
		cmd := exec.CommandContext(ctx, "runuser", "-u", appUser(app), "--", "tail", "-n", "100", "-F", filepath.Join(a.shared(app), "logs/php.log"))
		pr, pw := io.Pipe()
		cmd.Stdout = pw
		if cmd.Start() == nil {
			go func() { _ = cmd.Wait(); pw.Close() }()
			eachLine(pr, func(l string) { _ = emit(wire.LogLine{Line: l}) })
		}
	}()
	return stream(ctx, func(l string) {
		if !strings.HasPrefix(l, "tail: ") && !strings.HasPrefix(l, "==> ") && l != "" {
			_ = emit(wire.LogLine{Line: l})
		}
	}, "tail", append([]string{"-n", "100", "-F"}, files...)...)
}

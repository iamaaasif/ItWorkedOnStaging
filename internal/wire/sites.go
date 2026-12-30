package wire

import (
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Operations on what a server offers its apps: web server, PHP, databases,
// backups and the system itself.
const (
	OpStackInfo    = "stack.info"
	OpStackInstall = "stack.install"
	OpAppSetup     = "app.setup" // first install of a WordPress site
	OpAppURL       = "app.url"   // move a WordPress site to another address

	OpSiteApply  = "site.apply"
	OpSiteRemove = "site.remove"

	OpDBCreate = "db.create"
	OpDBGrant  = "db.grant" // let a user of a managed cluster use its database
	OpDBDrop   = "db.drop"

	OpBackupRun     = "backup.run"
	OpBackupRestore = "backup.restore"
	OpBackupForget  = "backup.forget"
	OpBackupDump    = "backup.dump"
	OpBackupTest    = "backup.test"
	OpConfigBackup  = "config.backup"

	OpSecurity      = "security.get"
	OpSecurityApply = "security.apply"
	OpReboot        = "server.reboot"
	OpAgentUpdate   = "agent.update"

	OpFileZip   = "file.zip"
	OpFileUnzip = "file.unzip"
)

// Stack is what is installed on a server.
type Stack struct {
	Nginx   bool     `json:"nginx"`
	Caddy   bool     `json:"caddy"` // read only: it was here before the panel, which adds its sites to it
	PHP     []string `json:"php"`
	MariaDB bool     `json:"mariadb"`
	Redis   bool     `json:"redis"`
}

// StackInstall asks for parts to be installed. It never removes anything.
type StackInstall struct {
	Stack
}

func (s Stack) Validate() error {
	for _, v := range s.PHP {
		if !slices.Contains(PHPVersions, v) {
			return errors.New("pick a PHP version from 8.1 to 8.5")
		}
	}
	return nil
}

// Database says how an app reaches its database.
type Database struct {
	Engine   string `json:"engine"` // mysql or pg
	Host     string `json:"host"`   // empty for the server's own MariaDB
	Port     int    `json:"port,omitempty"`
	Name     string `json:"name"`
	User     string `json:"user"`
	Password string `json:"password"`
	CA       string `json:"ca,omitempty"` // PEM, for managed clusters
}

func (d Database) Local() bool { return d.Host == "" }

var (
	reDBName = regexp.MustCompile(`^[a-z][a-z0-9_]{1,31}$`)
	reHost   = regexp.MustCompile(`^(\*\.)?([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)
	reAny    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,253}$`)
	reUser   = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	reSnap   = regexp.MustCompile(`^[a-f0-9]{8,64}$`)
)

func (d Database) Validate() error {
	switch {
	case d.Engine != "mysql" && d.Engine != "pg":
		return errors.New("only MySQL and PostgreSQL databases are supported")
	case d.Local() && d.Engine != "mysql":
		return errors.New("only MariaDB can run on the server itself")
	case !reDBName.MatchString(d.Name) || !reDBName.MatchString(d.User):
		return errors.New("database names are 2 to 32 lower-case letters, digits or underscores")
	case d.Password == "" || len(d.Password) > 200 || strings.ContainsAny(d.Password, "\n\r\x00'\"\\"):
		return errors.New("the database password isn't usable")
	case !d.Local() && (!reAny.MatchString(d.Host) || d.Port < 1 || d.Port > 65535):
		return errors.New("the database address isn't valid")
	}
	return nil
}

// AppDB is an app's own database on its server.
type AppDB struct {
	App string `json:"app"`
	Database
}

// DBGrant uses a cluster's admin login, once, to hand a database to its user.
type DBGrant struct {
	Database
	AdminUser     string `json:"adminUser"`
	AdminPassword string `json:"adminPassword"`
}

// AppSetup installs WordPress.
type AppSetup struct {
	Spec     AppSpec  `json:"spec"`
	Env      []EnvVar `json:"env"`
	DB       Database `json:"db"`
	URL      string   `json:"url"`
	Title    string   `json:"title"`
	User     string   `json:"user"`
	Email    string   `json:"email"`
	Password string   `json:"password"`
}

func (a AppSetup) Validate() error {
	if err := a.Spec.Validate(); err != nil {
		return err
	}
	if err := a.DB.Validate(); err != nil {
		return err
	}
	switch {
	case a.Spec.Kind != KindWordPress || a.DB.Engine != "mysql":
		return errors.New("WordPress needs a MySQL or MariaDB database")
	case !ValidURL(a.URL):
		return errors.New("the site address isn't valid")
	case !reUser.MatchString(a.User):
		return errors.New("the WordPress user name can have letters, digits, dots and dashes")
	case len(a.Password) < 12 || strings.ContainsAny(a.Password+a.Title+a.Email, "\n\r\x00"):
		return errors.New("the WordPress password needs at least 12 characters")
	case strings.ContainsAny(a.Password, "'\"\\"): // WordPress versions differ in how they hash these
		return errors.New("the WordPress password can't have quotes or backslashes in it")
	case !strings.Contains(a.Email, "@") || strings.HasPrefix(a.Email, "-"):
		return errors.New("enter an email address for the WordPress user")
	}
	return nil
}

type AppURL struct {
	Spec AppSpec `json:"spec"`
	URL  string  `json:"url"`
}

// ValidURL accepts a plain http or https address without a login in it.
func ValidURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && len(s) < 500 && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.User == nil && !strings.ContainsAny(s, " \t\r\n\"'\\;{}$`")
}

func ValidHost(h string) bool { return len(h) <= 253 && reHost.MatchString(h) }

// Site is one hostname and what answers on it.
type Site struct {
	Host     string   `json:"host"`
	Kind     string   `json:"kind"` // app, port or redirect
	App      *AppSpec `json:"app,omitempty"`
	Port     int      `json:"port,omitempty"`     // proxy to this local port
	Redirect string   `json:"redirect,omitempty"` // address to send people to
	KeepPath bool     `json:"keepPath,omitempty"`
	Cert     string   `json:"cert,omitempty"` // PEM chain; without one the site answers on port 80 only
	Key      string   `json:"key,omitempty"`
	AuthUser string   `json:"authUser,omitempty"`
	AuthHash string   `json:"authHash,omitempty"` // bcrypt
	NoIndex  bool     `json:"noIndex,omitempty"`
	Proxied  bool     `json:"proxied,omitempty"` // behind Cloudflare, so visitor addresses come in a header
}

func (s Site) Validate() error {
	if !ValidHost(s.Host) {
		return errors.New("that isn't a valid domain name")
	}
	switch s.Kind {
	case "app":
		if s.App == nil {
			return errors.New("pick an app")
		}
		if err := s.App.Validate(); err != nil {
			return err
		}
	case "port":
		if s.Port < 1 || s.Port > 65535 {
			return errors.New("the port must be between 1 and 65535")
		}
	case "redirect":
		if !ValidURL(s.Redirect) {
			return errors.New("the address to redirect to must start with https:// or http://")
		}
	default:
		return errors.New("pick what the domain points to")
	}
	if s.AuthUser != "" && (!reUser.MatchString(s.AuthUser) || strings.ContainsAny(s.AuthHash, ":\n\r") || s.AuthHash == "") {
		return errors.New("the user name can have letters, digits, dots and dashes")
	}
	return nil
}

type SiteRef struct {
	Host string `json:"host"`
}

// Repo is where backups go. It is sent with each backup job and never stored on
// the server.
type Repo struct {
	URL      string `json:"url"` // s3:https://endpoint/bucket/folder
	KeyID    string `json:"keyId"`
	Secret   string `json:"secret"`
	Region   string `json:"region,omitempty"`
	Password string `json:"password"` // encrypts the backups
}

func (r Repo) Validate() error {
	u, ok := strings.CutPrefix(r.URL, "s3:")
	if !ok || !ValidURL(u) || r.Password == "" || r.KeyID == "" || r.Secret == "" {
		return errors.New("the backup destination isn't complete")
	}
	if strings.ContainsAny(r.KeyID+r.Secret+r.Region+r.Password, "\n\r\x00") {
		return errors.New("the backup destination has characters that can't be used")
	}
	return nil
}

type Keep struct {
	Last    int `json:"last"`
	Daily   int `json:"daily"`
	Weekly  int `json:"weekly"`
	Monthly int `json:"monthly"`
}

type BackupRun struct {
	Repo Repo       `json:"repo"`
	Spec AppSpec    `json:"spec"`
	DBs  []Database `json:"dbs"`
	Keep Keep       `json:"keep"`
}

type Snapshot struct {
	ID    string    `json:"id"`
	At    time.Time `json:"at"`
	Bytes int64     `json:"bytes"` // size when restored
	Added int64     `json:"added"` // new data stored by this run
}

// BackupResult lists every snapshot left after old ones were cleared.
type BackupResult struct {
	New  Snapshot `json:"new"`
	Left []string `json:"left"`
}

// Restore puts a snapshot into an app, which may have another name or be on
// another server than the one that was backed up.
type Restore struct {
	Repo     Repo       `json:"repo"`
	Snapshot string     `json:"snapshot"`
	From     string     `json:"from"`    // name of the app that was backed up
	FromDBs  []string   `json:"fromDbs"` // in the order of DBs
	Spec     AppSpec    `json:"spec"`
	Env      []EnvVar   `json:"env"`
	Files    bool       `json:"files"`
	Data     bool       `json:"data"`
	DBs      []Database `json:"dbs"`
	URL      string     `json:"url,omitempty"` // new address of a WordPress site
}

type SnapshotRef struct {
	Repo     Repo   `json:"repo"`
	Snapshot string `json:"snapshot"`
}

// ConfigBackup stores a server's own settings: what is in /etc for the
// programs it runs, and the list of installed packages.
type ConfigBackup struct {
	Repo Repo `json:"repo"`
	Keep Keep `json:"keep"`
}

// BackupDump streams one part of a snapshot: the app's files as a zip, or one
// database as SQL.
type BackupDump struct {
	SnapshotRef
	App string `json:"app"` // empty for a server's settings
	DB  string `json:"db,omitempty"`
	Own bool   `json:"own,omitempty"` // of a database on its own; DB is its engine
}

func ValidSnapshot(s string) bool { return reSnap.MatchString(s) }

// Bytes is one piece of a streamed file.
type Bytes struct {
	Data []byte `json:"data"`
}

// Security is a server's firewall and login setup.
type Security struct {
	Firewall    bool     `json:"firewall"`
	SSHFrom     []string `json:"sshFrom"` // addresses; empty means anywhere
	Web         string   `json:"web"`     // all, cloudflare or none
	Also        []int    `json:"also"`    // more ports open to everyone
	SSHKeysOnly bool     `json:"sshKeysOnly"`
	AutoUpdates bool     `json:"autoUpdates"`
	RebootAt    string   `json:"rebootAt"` // "04:00" restarts for updates then; empty never
	SwapMB      int      `json:"swapMB"`
	Timezone    string   `json:"timezone"`
	Hostname    string   `json:"hostname"`
	SSHPort     int      `json:"sshPort"` // 0 keeps the present one
	HasKeys     bool     `json:"hasKeys"` // read only: someone can log in with a key
	Rules       []string `json:"rules"`   // read only
	// Listening is read only: what a firewall could cut off.
	Listening []OpenPort `json:"listening"`
}

var (
	reClock = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
	reZone  = regexp.MustCompile(`^[A-Za-z]+(/[A-Za-z0-9_+-]+){0,2}$`)
	reLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,61}[a-z0-9])?$`)
)

func (s Security) Validate() error {
	for _, a := range s.SSHFrom {
		if !validAddr(a) {
			return errors.New(a + " isn't an address such as 203.0.113.4 or 10.0.0.0/8")
		}
	}
	for _, p := range s.Also {
		if p < 1 || p > 65535 {
			return errors.New("ports are between 1 and 65535")
		}
	}
	switch {
	case s.SSHPort < 0 || s.SSHPort > 65535 || s.SSHPort == 80 || s.SSHPort == 443:
		return errors.New("the SSH port must be between 1 and 65535, and not a web port")
	case s.Web != "all" && s.Web != "cloudflare" && s.Web != "none":
		return errors.New("pick who can reach the web ports")
	case s.RebootAt != "" && !reClock.MatchString(s.RebootAt):
		return errors.New("the restart time must look like 04:00")
	case s.SwapMB < 0 || s.SwapMB > 32768:
		return errors.New("swap can be up to 32 GB")
	case !reZone.MatchString(s.Timezone):
		return errors.New("the time zone must look like Asia/Dhaka or UTC")
	case !reLabel.MatchString(s.Hostname):
		return errors.New("the hostname isn't valid")
	}
	return nil
}

// AgentUpdate names a new agent. Sig is the release key's signature of what
// ReleaseText returns, so not even the panel can make an agent run a program
// that wasn't built by whoever holds that key.
type AgentUpdate struct {
	SHA256  string `json:"sha256"`
	Version string `json:"version"`
	Sig     []byte `json:"sig"`
}

func ReleaseText(version, arch, sha256 string) []byte {
	return []byte("iwos-agent release\n" + version + "\n" + arch + "\n" + sha256 + "\n")
}

// CloudflareRanges are the addresses Cloudflare connects from
// (https://www.cloudflare.com/ips/).
var CloudflareRanges = []string{
	"173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22", "141.101.64.0/18", "108.162.192.0/18",
	"190.93.240.0/20", "188.114.96.0/20", "197.234.240.0/22", "198.41.128.0/17", "162.158.0.0/15", "104.16.0.0/13",
	"104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22",
	"2400:cb00::/32", "2606:4700::/32", "2803:f800::/32", "2405:b500::/32", "2405:8100::/32", "2a06:98c0::/29", "2c0f:f248::/32",
}

func validAddr(s string) bool {
	if _, err := netip.ParseAddr(s); err == nil && !strings.Contains(s, "%") {
		return true
	}
	_, err := netip.ParsePrefix(s)
	return err == nil
}

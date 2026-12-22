package wire

import (
	"errors"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Operations an agent accepts. There is deliberately no "run a command"
// operation: anything new has to be added here and implemented as a typed call.
const (
	OpServices      = "services.list"
	OpServiceAction = "service.action"

	OpAppProvision = "app.provision"
	OpAppDeploy    = "app.deploy"
	OpAppActivate  = "app.activate" // roll back, or restart without downtime
	OpAppStatus    = "app.status"
	OpAppLogs      = "app.logs"
	OpAppTrash     = "app.trash"
	OpAppRestore   = "app.restore"

	OpFileList    = "file.list"
	OpFileRead    = "file.read"
	OpFileWrite   = "file.write"
	OpFileMkdir   = "file.mkdir"
	OpFileRename  = "file.rename"
	OpFileTrash   = "file.trash"
	OpFileTrashed = "file.trashed"
	OpFileRestore = "file.restore"
	OpFileSearch  = "file.search"
)

// Events an agent sends on its own.
const (
	EvHello   = "hello"
	EvMetrics = "metrics"
)

// TrashDays is how long deleted things can be brought back.
const TrashDays = 7

// MaxEdit is the largest file that can be edited in the browser.
const MaxEdit = 512 << 10

type Hello struct {
	Version  string `json:"version"`
	Hostname string `json:"hostname"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	CPUs     int    `json:"cpus"`
	MemTotal uint64 `json:"memTotal"`
	Mode     string `json:"mode"`
	// Supported says whether the panel may change this kind of system at all.
	Supported bool `json:"supported"`
	// CyberPanel says whether that is installed.
	CyberPanel bool `json:"cyberPanel"`
}

type Metrics struct {
	At        time.Time `json:"at"`
	CPU       float64   `json:"cpu"` // percent of all cores
	Load1     float64   `json:"load1"`
	MemUsed   uint64    `json:"memUsed"`
	MemTotal  uint64    `json:"memTotal"`
	DiskUsed  uint64    `json:"diskUsed"`
	DiskTotal uint64    `json:"diskTotal"`
	NetIn     float64   `json:"netIn"` // bytes per second
	NetOut    float64   `json:"netOut"`
	Uptime    int64     `json:"uptime"`           // seconds
	Down      []string  `json:"down,omitempty"`   // managed services and apps that have failed
	Reboot    bool      `json:"reboot,omitempty"` // an update waits for a restart
}

type Service struct {
	Name   string `json:"name"`
	Desc   string `json:"desc"`
	Active string `json:"active"`
	Sub    string `json:"sub"`
	Memory uint64 `json:"memory"`
	Since  string `json:"since"`
}

type ServiceAction struct {
	Name   string `json:"name"`
	Action string `json:"action"` // restart or reload
}

// Kinds of app. An empty kind is a Node app.
const (
	KindNode      = "node"
	KindWordPress = "wordpress"
	KindPHP       = "php"
	KindStatic    = "static"
)

// AppSpec is the desired state of one app.
type AppSpec struct {
	Name       string `json:"name"`
	Kind       string `json:"kind,omitempty"`
	PHP        string `json:"php,omitempty"`    // version, for PHP and WordPress
	Public     string `json:"public,omitempty"` // web folder inside a release, for PHP and static sites from Git
	Cron       []Cron `json:"cron,omitempty"`
	Node       string `json:"node"` // major version
	Repo       string `json:"repo"`
	Branch     string `json:"branch"`
	Install    string `json:"install"`
	Build      string `json:"build"`
	Start      string `json:"start"`
	Port       int    `json:"port"` // the app owns Port and Port+1
	HealthPath string `json:"healthPath"`
	HealthSecs int    `json:"healthSecs"`
	MemoryMB   int    `json:"memoryMB"`
}

// Cron is one scheduled command, run as the app's own user.
type Cron struct {
	When    string `json:"when"` // five fields
	Command string `json:"command"`
}

// IsNode, FromGit and UsesPHP save everyone from comparing kinds.
func (s AppSpec) IsNode() bool  { return s.Kind == "" || s.Kind == KindNode }
func (s AppSpec) UsesPHP() bool { return s.Kind == KindPHP || s.Kind == KindWordPress }
func (s AppSpec) FromGit() bool { return s.Kind != KindWordPress && s.Repo != "" }

// PHPVersions can be installed side by side.
var PHPVersions = []string{"8.1", "8.2", "8.3", "8.4", "8.5"}

var (
	reCron   = regexp.MustCompile(`^[0-9*/,-]{1,40}( [0-9*/,-]{1,40}){4}$`)
	rePublic = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]*(/[A-Za-z0-9_-][A-Za-z0-9._-]*)*$`)
	reName   = regexp.MustCompile(`^[a-z][a-z0-9-]{1,27}$`)
	reBranch = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/-]{0,199}$`)
	reScp    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*@[A-Za-z0-9][A-Za-z0-9.-]*:[A-Za-z0-9_./~-]+$`)
	reNode   = regexp.MustCompile(`^[1-9][0-9]$`)
	reEnvKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	reRel    = regexp.MustCompile(`^r-[0-9]{4,8}$`)
	reHealth = regexp.MustCompile(`^/[A-Za-z0-9._~/?=&%-]{0,200}$`)
)

func ValidName(s string) bool    { return reName.MatchString(s) && !strings.HasSuffix(s, "-") }
func ValidEnvKey(s string) bool  { return reEnvKey.MatchString(s) }
func ValidRelease(s string) bool { return reRel.MatchString(s) }

// Validate is run by the panel for a clear error, and again by the agent,
// which never trusts what it is sent.
func (s AppSpec) Validate() error {
	oneLine := func(v string) bool { return len(v) <= 1000 && !strings.ContainsAny(v, "\n\r\x00") }
	switch {
	case !ValidName(s.Name):
		return errors.New("app name must be 2 to 28 lower-case letters, digits or dashes, starting with a letter")
	case !s.IsNode() && !s.UsesPHP() && s.Kind != KindStatic:
		return errors.New("that kind of app isn't known")
	case s.UsesPHP() && !slices.Contains(PHPVersions, s.PHP):
		return errors.New("pick a PHP version from 8.1 to 8.5")
	case (s.IsNode() || s.Node != "") && (!reNode.MatchString(s.Node) || s.Node < "18"):
		return errors.New("Node version must be a major version, 18 or newer")
	case s.Public != "" && !rePublic.MatchString(s.Public):
		return errors.New("the web folder must be a plain path such as public or dist")
	case len(s.Cron) > 50:
		return errors.New("an app can have up to 50 scheduled commands")
	}
	for _, c := range s.Cron {
		if !reCron.MatchString(c.When) {
			return errors.New("a schedule needs five fields, such as */5 * * * *")
		}
		if !oneLine(c.Command) || strings.TrimSpace(c.Command) == "" {
			return errors.New("a scheduled command must be a single line")
		}
	}
	if s.Port < 1024 || s.Port > 65000 {
		return errors.New("port must be between 1024 and 65000")
	}
	if !s.IsNode() && !s.FromGit() {
		return nil
	}
	switch {
	case !validRepo(s.Repo):
		return errors.New("repository must be an https:// address without a password in it, or an SSH address such as git@bitbucket.org:team/app.git")
	case !reBranch.MatchString(s.Branch) || strings.Contains(s.Branch, ".."):
		return errors.New("branch name isn't valid")
	case !oneLine(s.Install) || !oneLine(s.Build) || !oneLine(s.Start):
		return errors.New("commands must be a single line")
	case !s.IsNode():
		return nil
	case strings.TrimSpace(s.Start) == "":
		return errors.New("a start command is needed")
	case s.HealthPath != "" && !reHealth.MatchString(s.HealthPath):
		return errors.New("health check path must start with /")
	case s.HealthSecs < 1 || s.HealthSecs > 300:
		return errors.New("health check time must be 1 to 300 seconds")
	case s.MemoryMB < 64 || s.MemoryMB > 262144:
		return errors.New("memory limit must be at least 64 MB")
	}
	return nil
}

func validRepo(r string) bool {
	if len(r) > 500 {
		return false
	}
	if reScp.MatchString(r) {
		return true
	}
	u, err := url.Parse(r)
	if err != nil || u.Host == "" || len(u.Path) < 2 || strings.ContainsAny(r, " \n\r\t") || strings.HasPrefix(u.Host, "-") {
		return false
	}
	switch u.Scheme {
	case "https":
		return u.User == nil
	case "ssh":
		_, hasPw := u.User.Password()
		return !hasPw && !strings.HasPrefix(u.User.Username(), "-")
	}
	return false
}

// CleanRel normalises a path inside an app folder to a relative one.
func CleanRel(p string) string {
	p = strings.TrimPrefix(path.Clean("/"+p), "/")
	if p == "" {
		return "."
	}
	return p
}

type EnvVar struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type ProvisionResult struct {
	DeployKey string `json:"deployKey"` // public half
}

type Deploy struct {
	Spec    AppSpec  `json:"spec"`
	Release string   `json:"release"`
	Env     []EnvVar `json:"env"`
}

// Activate starts a release that is already on the server and moves traffic to
// it. An empty Release means the one that is live now.
type Activate struct {
	Spec    AppSpec  `json:"spec"`
	Release string   `json:"release"`
	Env     []EnvVar `json:"env"`
}

type AppRef struct {
	App string `json:"app"`
}

// Progress is one streamed line of a long operation.
type Progress struct {
	Step string `json:"step"`
	Line string `json:"line,omitempty"`
	Done bool   `json:"done,omitempty"`
	Ms   int64  `json:"ms,omitempty"`
}

type ReleaseInfo struct {
	Release string `json:"release"`
	Commit  string `json:"commit"`
	Subject string `json:"subject"`
}

type AppStatus struct {
	State    string   `json:"state"` // running, stopped, failed, new
	Release  string   `json:"release"`
	Port     int      `json:"port"`
	Node     string   `json:"node"`
	Memory   uint64   `json:"memory"`
	Since    string   `json:"since"`
	Restarts int      `json:"restarts"`
	Releases []string `json:"releases"`
}

type LogLine struct {
	Line string `json:"line"`
}

type FileRef struct {
	App  string `json:"app"`
	Path string `json:"path"`
}

type FileEntry struct {
	Name     string    `json:"name"`
	Path     string    `json:"path,omitempty"`
	Dir      bool      `json:"dir"`
	Link     string    `json:"link,omitempty"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
	Mode     string    `json:"mode"`
}

type FileList struct {
	Path     string      `json:"path"`
	Writable bool        `json:"writable"`
	Entries  []FileEntry `json:"entries"`
	More     bool        `json:"more"`
}

type FileRead struct {
	App    string `json:"app"`
	Path   string `json:"path"`
	Offset int64  `json:"offset"` // negative counts from the end
	Limit  int64  `json:"limit"`
}

type FileChunk struct {
	Size     int64  `json:"size"`
	Offset   int64  `json:"offset"`
	Data     []byte `json:"data"`
	Mode     string `json:"mode"`
	Writable bool   `json:"writable"`
	Masked   bool   `json:"masked"`
	Sum      string `json:"sum,omitempty"` // set when the whole file was read
}

// FileWrite sends one piece of a file. The pieces of one upload share an ID,
// and nothing is visible under Path until Final.
type FileWrite struct {
	App     string `json:"app"`
	Path    string `json:"path"`
	Upload  string `json:"upload"`
	Offset  int64  `json:"offset"`
	Data    []byte `json:"data"`
	Final   bool   `json:"final"`
	IfSum   string `json:"ifSum,omitempty"` // refuse if the file changed since it was read
	NewOnly bool   `json:"newOnly"`
	More    bool   `json:"-"` // for the panel: the browser has more to send
}

type FileRename struct {
	App  string `json:"app"`
	From string `json:"from"`
	To   string `json:"to"`
}

type Trashed struct {
	ID      string    `json:"id"`
	Path    string    `json:"path"`
	Why     string    `json:"why"` // deleted or replaced
	Dir     bool      `json:"dir"`
	Size    int64     `json:"size"`
	At      time.Time `json:"at"`
	PurgeAt time.Time `json:"purgeAt"`
}

type FileRestore struct {
	App string `json:"app"`
	ID  string `json:"id"`
}

type FileSearch struct {
	App   string `json:"app"`
	Query string `json:"query"`
}

type FileHit struct {
	Path string `json:"path"`
	Line int    `json:"line,omitempty"` // 0 when the name matched
	Text string `json:"text,omitempty"`
}

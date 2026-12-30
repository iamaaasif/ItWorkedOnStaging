package wire

import (
	"errors"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Operations on Docker apps: what one compose file describes. They use the
// Docker that is on the server, and images always come from a registry.
const (
	OpDockerList    = "docker.list"
	OpDockerInfo    = "docker.info"
	OpDockerLogs    = "docker.logs"
	OpDockerEnv     = "docker.env"
	OpDockerFile    = "docker.file"
	OpDockerAction  = "docker.action"
	OpDockerDeploy  = "docker.deploy"
	OpDockerEnvSave = "docker.env.save"
	OpDockerSave    = "docker.file.save"
	OpDockerCreate  = "docker.create"
	OpDockerRemove  = "docker.remove"
	OpDockerInstall = "docker.install"
	OpDockerLogin   = "docker.login"
	OpDockerBackup  = "docker.backup"
	OpDockerRestore = "docker.restore"
	OpDockerImages  = "docker.images"
	OpDockerClean   = "docker.clean"
)

// DockerRef finds a Docker app. Without a folder, its containers say where it is.
type DockerRef struct {
	Project string   `json:"project"` // Compose's name for it
	Dir     string   `json:"dir,omitempty"`
	Files   []string `json:"files,omitempty"` // compose files, as full paths
}

// DockerSpec says how new versions of a Docker app are put live.
type DockerSpec struct {
	DockerRef
	VersionVar string   `json:"versionVar"`        // variable in the compose file that holds the version
	Vars       []EnvVar `json:"vars"`              // others the compose file needs that aren't in .env
	Migrate    string   `json:"migrate,omitempty"` // service that runs once before a new version starts
	Health     string   `json:"health,omitempty"`  // address on the server itself
	HealthSecs int      `json:"healthSecs"`
	// Script and Back are the app's own scripts, in its folder. They replace
	// the steps above, so that deploys from elsewhere and from here agree.
	Script string `json:"script,omitempty"` // gets the version as its argument
	Back   string `json:"back,omitempty"`
}

var (
	reProject = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	reService = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	reTag     = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	reScript  = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*(/[A-Za-z0-9_][A-Za-z0-9._-]*)*$`)
)

func ValidProject(s string) bool  { return reProject.MatchString(s) }
func ValidService(s string) bool  { return reService.MatchString(s) }
func ValidImageTag(s string) bool { return reTag.MatchString(s) }
func cleanAbs(p string) bool {
	return path.IsAbs(p) && path.Clean(p) == p && !strings.ContainsAny(p, "\n\r\x00,")
}
func (r DockerRef) Known() bool     { return r.Dir != "" }
func (r DockerRef) EnvFile() string { return path.Join(r.Dir, ".env") }

func (r DockerRef) Validate() error {
	if !ValidProject(r.Project) {
		return errors.New("a Docker app's name has lower-case letters, digits, dashes and underscores")
	}
	if r.Dir == "" && len(r.Files) == 0 {
		return nil
	}
	if !cleanAbs(r.Dir) || r.Dir == "/" || len(r.Files) == 0 || slices.ContainsFunc(r.Files, func(f string) bool { return !cleanAbs(f) }) {
		return errors.New("the folder and compose files must be full paths, such as /opt/shop and /opt/shop/compose.yml")
	}
	return nil
}

func (s DockerSpec) Validate() error {
	if err := s.DockerRef.Validate(); err != nil {
		return err
	}
	for _, v := range s.Vars {
		if !ValidEnvKey(v.Key) || strings.ContainsAny(v.Value, "\n\r\x00") {
			return errors.New("a compose variable needs a plain name and a value on one line")
		}
	}
	switch {
	case !s.Known():
		return errors.New("the app's folder and compose file aren't known")
	case s.VersionVar != "" && !ValidEnvKey(s.VersionVar):
		return errors.New("the version variable needs a plain name, such as APP_TAG")
	case s.Migrate != "" && !ValidService(s.Migrate):
		return errors.New("that isn't the name of a service")
	case s.Health != "" && !localURL(s.Health):
		return errors.New("the health check must be an address on the server itself, such as http://127.0.0.1:4000/health")
	case s.HealthSecs < 5 || s.HealthSecs > 900:
		return errors.New("health check time must be 5 to 900 seconds")
	case s.Script != "" && !reScript.MatchString(s.Script) || s.Back != "" && !reScript.MatchString(s.Back):
		return errors.New("a script must be a file in the app's folder, such as deploy.sh")
	case s.Script == "" && s.Back != "":
		return errors.New("a script for going back needs a deploy script too")
	case s.Script != "" && s.VersionVar == "":
		return errors.New("a deploy script needs the version variable too, so the panel can see what runs")
	}
	return nil
}

func localURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && ValidURL(s) && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1")
}

type DockerContainer struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Service string `json:"service"`
	Image   string `json:"image"`
	State   string `json:"state"`  // running, exited, restarting, paused, dead, created
	Health  string `json:"health"` // healthy, unhealthy, starting or empty
	Status  string `json:"status"` // in Docker's words
	Ports   []int  `json:"ports"`  // on the server
	Memory  uint64 `json:"memory"`
}

type DockerApp struct {
	DockerRef
	Containers []DockerContainer `json:"containers"`
}

type DockerList struct {
	Docker  string            `json:"docker"`  // version, empty when it isn't installed or doesn't run
	Compose bool              `json:"compose"` // docker compose works
	Apps    []DockerApp       `json:"apps"`
	Others  []DockerContainer `json:"others"` // started without Compose
}

// DockerInfo is one app, with what its compose file says about it.
type DockerInfo struct {
	DockerApp
	Version         string          `json:"version"` // that runs now
	VersionConflict bool            `json:"versionConflict,omitempty"`
	MissingServices []string        `json:"missingServices"` // nil when the active service counts are unknown
	Services        []DockerService `json:"services"`        // from the compose file
	Suggest         DockerSpec      `json:"suggest"`
	Scripts         []string        `json:"scripts"`
	History         []DockerRelease `json:"history"`   // newest first
	Databases       []string        `json:"databases"` // services a backup dumps
	Volumes         []string        `json:"volumes"`
	Outside         []string        `json:"outside"` // folders its containers use that no backup holds
	EnvSaves        []int64         `json:"envSaves"`
	Problem         string          `json:"problem"` // why the compose file couldn't be read
}

type DockerService struct {
	Name     string   `json:"name"`
	Image    string   `json:"image"`
	Profiles []string `json:"profiles"`
	Build    bool     `json:"build"`
}

type DockerRelease struct {
	Version string   `json:"version"`
	Vars    []EnvVar `json:"vars"`
	At      int64    `json:"at"`
	Seen    bool     `json:"seen"` // it already ran when the panel first deployed
}

type DockerAction struct {
	DockerRef
	Target string `json:"target"` // a service or container, or empty for the whole app
	Action string `json:"action"` // start, stop or restart
}

type DockerDeploy struct {
	Spec    DockerSpec `json:"spec"`
	Version string     `json:"version"`
	Back    int64      `json:"back,omitempty"` // time of the release to go back to, or DockerBefore
}

// DockerBefore runs the app's own script for going back, which knows best what
// ran before, also when a deploy came from elsewhere.
const DockerBefore = -1

type DockerEnv struct {
	Vars  []EnvVar `json:"vars"`
	Text  string   `json:"text"` // the whole file
	Sum   string   `json:"sum"`
	Saves []int64  `json:"saves"` // earlier versions kept
}

type DockerEnvSave struct {
	Spec  DockerSpec `json:"spec"`
	Set   []EnvVar   `json:"set"`
	Unset []string   `json:"unset"`
	IfSum string     `json:"ifSum"`
	Undo  int64      `json:"undo,omitempty"` // put this earlier version back instead
	Text  string     `json:"text,omitempty"` // or this file. Set and Unset say the same for older agents
	Apply bool       `json:"apply"`
}

type DockerFile struct {
	Path string `json:"path"`
	Text string `json:"text"`
	Sum  string `json:"sum"`
}

type DockerFileSave struct {
	Spec  DockerSpec `json:"spec"`
	Text  string     `json:"text"`
	IfSum string     `json:"ifSum"`
}

type DockerCreate struct {
	Project string `json:"project"`
	Compose string `json:"compose"`
	Env     string `json:"env"`
}

// DockerImage is one image on a server. Keep says why it stays; one without a
// reason can go.
type DockerImage struct {
	ID    string   `json:"id"`
	Names []string `json:"names"` // empty for what a newer build left behind
	Bytes int64    `json:"bytes"` // counts layers that other images share
	At    int64    `json:"at"`    // when it was built
	Used  bool     `json:"used"`
	Keep  string   `json:"keep"`
	Local bool     `json:"local"` // no registry is known to have it
}

type DockerImages struct {
	Images []DockerImage `json:"images"`
	Cache  int64         `json:"cache"` // bytes that building left and nothing uses
}

// DockerClean removes these images. The agent leaves out any that has got a
// reason to stay since.
type DockerClean struct {
	IDs   []string `json:"ids"`
	Cache bool     `json:"cache"`
}

type DockerCleaned struct {
	Images int   `json:"images"`
	Freed  int64 `json:"freed"`
}

type DockerLogin struct {
	Registry string `json:"registry"`
	User     string `json:"user"`
	Password string `json:"password"`
}

func (l DockerLogin) Validate() error {
	host, port, _ := strings.Cut(l.Registry, ":")
	switch {
	case !reAny.MatchString(host) || strings.HasPrefix(host, "-") || strings.Trim(port, "0123456789") != "":
		return errors.New("the registry must look like ghcr.io")
	case l.User == "" || strings.HasPrefix(l.User, "-") || l.Password == "" || strings.ContainsAny(l.User+l.Password, "\n\r\x00"):
		return errors.New("enter the user name and the token")
	}
	return nil
}

// DockerDetail is what a backup of a Docker app holds.
type DockerDetail struct {
	Spec    DockerSpec     `json:"spec"`
	Version string         `json:"version"`
	Volumes []DockerVolume `json:"volumes"`
	DBs     []DockerDBDump `json:"dbs"`
}

type DockerVolume struct {
	Name string `json:"name"`
	Path string `json:"path"` // of its content
}

type DockerDBDump struct {
	Service string   `json:"service"`
	Engine  string   `json:"engine"` // pg or mysql
	Names   []string `json:"names"`
}

type DockerBackup struct {
	Repo Repo       `json:"repo"`
	Spec DockerSpec `json:"spec"`
	Keep Keep       `json:"keep"`
}

type DockerBackupResult struct {
	BackupResult
	Detail DockerDetail `json:"detail"`
}

type DockerRestore struct {
	Repo     Repo         `json:"repo"`
	Snapshot string       `json:"snapshot"`
	Detail   DockerDetail `json:"detail"`
	Files    bool         `json:"files"` // the app's folder with its env vars
	Data     bool         `json:"data"`  // volumes and databases
	New      bool         `json:"new"`   // only where the app isn't yet
}

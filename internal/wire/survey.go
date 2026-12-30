package wire

import "time"

// Operations for servers that already run something.
const (
	OpSurvey  = "survey.get"
	OpModeSet = "mode.set"
)

// ModeWatch makes the agent refuse everything that would change the server.
// Servers that already ran something when they were attached start this way.
const (
	ModeWatch  = "watch"
	ModeManage = "manage"
)

// ReadOnly lists the operations a watch-only agent still answers. Anything new
// is refused there until it is added here.
var ReadOnly = map[string]bool{
	OpSurvey: true, OpModeSet: true, OpServices: true, OpStackInfo: true, OpSecurity: true, OpGuard: true,
	OpMailStatus: true, OpAppStatus: true, OpAppLogs: true, OpFileList: true, OpFileRead: true, OpFileTrashed: true,
	OpFileSearch: true, OpFileZip: true, OpAgentUpdate: true,
	OpDockerList: true, OpDockerInfo: true, OpDockerLogs: true, OpDockerEnv: true, OpDockerFile: true, OpDockerImages: true,
	OpRunList: true, OpRunLogs: true, OpRunLogZip: true,
	OpHostDBs: true, OpDockerDBs: true, OpDockerDBTables: true, OpDockerDBRows: true, OpDockerDBQuery: true, OpMongoCount: true,
	OpDBSlow: true, OpDockerDBSlow: true,
	OpPlaceList: true, OpPlaceRead: true, OpPlaceSize: true, OpPlaceZip: true,
	OpCyber: true, OpCyberConnect: true, OpCyberDisconnect: true,
}

type Mode struct {
	Mode string `json:"mode"`
}

// Survey is what already runs on a server that the panel didn't set up.
// Finding it only reads files and process lists.
type Survey struct {
	At        time.Time   `json:"at"`
	Panel     string      `json:"panel"` // CyberPanel, Plesk and the like
	Web       []string    `json:"web"`   // web servers
	Sites     []FoundSite `json:"sites"`
	Apps      []FoundApp  `json:"apps"`
	Databases []FoundDB   `json:"databases"`
	Mail      *FoundMail  `json:"mail"`
	Firewall  string      `json:"firewall"`
	Ports     []OpenPort  `json:"ports"` // reachable from outside, as far as the server itself can tell
	Notes     []string    `json:"notes"` // what the panel leaves alone or can't do here
}

type FoundSite struct {
	Host      string   `json:"host"`
	Aliases   []string `json:"aliases"`
	Server    string   `json:"server"`
	Root      string   `json:"root"`
	Proxy     string   `json:"proxy"`
	PHP       string   `json:"php"`
	WordPress string   `json:"wordpress"` // version
	CertUntil int64    `json:"certUntil"`
	Config    string   `json:"config"`
}

type FoundApp struct {
	Name   string `json:"name"`
	Runner string `json:"runner"` // pm2, systemd or docker
	Dir    string `json:"dir"`
	Start  string `json:"start"`
	User   string `json:"user"`
	Ports  []int  `json:"ports"`
	State  string `json:"state"`
	Memory uint64 `json:"memory"`
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
}

type FoundDB struct {
	Engine string `json:"engine"`
	Name   string `json:"name"`
	Bytes  int64  `json:"bytes"`
}

type FoundMail struct {
	Software []string `json:"software"`
	Domains  []string `json:"domains"`
	Boxes    int      `json:"boxes"`
}

type OpenPort struct {
	Port    int    `json:"port"`
	Program string `json:"program"`
}

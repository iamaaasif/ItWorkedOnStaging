package wire

import (
	"errors"
	"path"
	"strings"
)

// Operations on apps that ran before the panel came, under PM2 or as a systemd
// service. They stay where they are and under what runs them.
const (
	OpRunList    = "run.list"
	OpRunLogs    = "run.logs"
	OpRunLogZip  = "run.logs.zip"
	OpRunLogDrop = "run.logs.empty"
	OpRunAction  = "run.action"
	OpRunUpdate  = "run.update"
)

const (
	RunnerPM2     = "pm2"
	RunnerSystemd = "systemd"
)

// RunRef names one such app. Home is the folder of the PM2 it runs under.
type RunRef struct {
	Runner string `json:"runner"`
	Home   string `json:"home"`
	Name   string `json:"name"`
}

func (r RunRef) Validate() error {
	if r.Name == "" || len(r.Name) > 200 || strings.ContainsAny(r.Name, "\n\r\x00") ||
		r.Runner == RunnerPM2 && !cleanAbs(r.Home) || r.Runner == RunnerSystemd && r.Home != "" || r.Runner != RunnerPM2 && r.Runner != RunnerSystemd {
		return errors.New("that isn't an app under PM2 or systemd")
	}
	return nil
}

type RunApp struct {
	RunRef
	User     string   `json:"user"`
	Dir      string   `json:"dir"`
	Start    string   `json:"start"`
	State    string   `json:"state"`  // running, starting, stopped or failed
	Count    int      `json:"count"`  // processes under PM2
	Reload   bool     `json:"reload"` // it can take over without a gap
	Restarts int      `json:"restarts"`
	Since    int64    `json:"since"`
	Memory   uint64   `json:"memory"`
	Ports    []int    `json:"ports"`
	Repo     string   `json:"repo"`
	Branch   string   `json:"branch"`
	LogFiles bool     `json:"logFiles"` // files of its own, which can be emptied
	LogBytes int64    `json:"logBytes"`
	Suggest  []string `json:"suggest"` // commands that would update it
}

type RunAction struct {
	RunRef
	Action string `json:"action"` // start, stop, restart or reload
}

// RunSpec says how such an app is updated.
type RunSpec struct {
	Dir        string   `json:"dir"`
	Commands   []string `json:"commands"`
	After      string   `json:"after"` // restart, reload, or empty when a command does it
	Health     string   `json:"health"`
	HealthSecs int      `json:"healthSecs"`
}

func (s RunSpec) Validate() error {
	switch {
	case !cleanAbs(s.Dir) || s.Dir == path.Dir(s.Dir):
		return errors.New("the folder must be a full path, such as /var/www/shop")
	case len(s.Commands) == 0 || len(s.Commands) > 20:
		return errors.New("write 1 to 20 commands, one per line")
	case s.After != "" && s.After != "restart" && s.After != "reload":
		return errors.New("pick restart, reload or nothing")
	case s.Health != "" && !localURL(s.Health):
		return errors.New("the health check must be an address on the server itself, such as http://127.0.0.1:3000/")
	case s.HealthSecs < 5 || s.HealthSecs > 900:
		return errors.New("health check time must be 5 to 900 seconds")
	}
	for _, c := range s.Commands {
		if strings.TrimSpace(c) == "" || len(c) > 2000 || strings.ContainsAny(c, "\n\r\x00") {
			return errors.New("a command must be one line")
		}
	}
	return nil
}

type RunUpdate struct {
	RunRef
	Spec RunSpec `json:"spec"`
}

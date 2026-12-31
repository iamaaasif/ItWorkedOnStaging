package wire

// EvUpdate tells that the code of an app under PM2 or systemd changed, and how
// the app was after it.
const EvUpdate = "app.updated"

const (
	UpdateRuns    = "runs"
	UpdateWaits   = "waits" // the code changed, but the app wasn't restarted
	UpdateStopped = "stopped"
	UpdateCrashes = "crashes" // it keeps restarting
	UpdateBack    = "back"    // it runs again after one of the two before
)

// AppUpdate is about all apps that run from one folder.
type AppUpdate struct {
	Apps  []string `json:"apps"`
	Dir   string   `json:"dir"`
	State string   `json:"state"`
	// These are empty for code that isn't a Git copy.
	Branch  string `json:"branch"`
	Commit  string `json:"commit"`
	Message string `json:"message"`
	Author  string `json:"author"`
}

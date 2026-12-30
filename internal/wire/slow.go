package wire

const (
	OpDBSlow       = "db.slow"        // of an app's own database
	OpDockerDBSlow = "docker.db.slow" // of one in a container or on the server itself
)

// DBSlow is what keeps a database busy. It comes from what the database keeps
// anyway: asking for it turns nothing on.
type DBSlow struct {
	Running []DBRunning   `json:"running"`
	Queries []DBSlowQuery `json:"queries"`
	Source  string        `json:"source"`  // where the list comes from, and what it leaves out
	Missing string        `json:"missing"` // why there is no list, and what would give one
}

// DBRunning is a statement that runs right now, with its values.
type DBRunning struct {
	Query string  `json:"query"`
	Secs  float64 `json:"secs"`
	User  string  `json:"user"`
	State string  `json:"state"`
}

// DBSlowQuery is every run of a statement together, without its values.
type DBSlowQuery struct {
	Query string  `json:"query"`
	Calls int64   `json:"calls"`
	Avg   float64 `json:"avg"` // milliseconds
	Max   float64 `json:"max"`
	Total float64 `json:"total"`
	Rows  int64   `json:"rows"` // given back, on average
	Read  int64   `json:"read"` // looked at to find them, on average; -1 when not known
	Note  string  `json:"note"`
}

package wire

import (
	"errors"
	"strings"
)

// Looking into an app's database. The agent logs in as the app's own database
// user, so nothing outside that database can be reached.
const (
	OpDBTables = "db.tables"
	OpDBRows   = "db.rows"
	OpDBQuery  = "db.query" // read only
	OpDBChange = "db.change"
)

// Limits that keep a careless query from filling memory here or there.
const (
	MaxSQL  = 20000
	MaxRows = 200
	MaxCell = 4000
)

type DBTable struct {
	Name  string `json:"name"`
	View  bool   `json:"view"`
	Rows  int64  `json:"rows"` // an estimate
	Bytes int64  `json:"bytes"`
}

type DBColumn struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Null    bool   `json:"null"`
	Key     bool   `json:"key"` // part of the primary key
	Default string `json:"default"`
}

// DBRows asks for one page of a table.
type DBRows struct {
	Database
	Table  string `json:"table"`
	Offset int64  `json:"offset"`
	Sort   string `json:"sort,omitempty"`
	Desc   bool   `json:"desc,omitempty"`
	Column string `json:"column,omitempty"` // keep rows where this column contains Find
	Find   string `json:"find,omitempty"`
	Filter string `json:"filter,omitempty"` // MongoDB: which documents, in its own query language
}

type DBSQL struct {
	Database
	SQL string `json:"sql"`
}

func (q DBSQL) Validate() error {
	if err := q.Database.Validate(); err != nil {
		return err
	}
	return validSQL(q.SQL)
}

func validSQL(s string) error {
	if strings.TrimSpace(s) == "" || len(s) > MaxSQL || strings.ContainsRune(s, 0) {
		return errors.New("enter one SQL statement of up to 20,000 characters")
	}
	return nil
}

// DBResult is what came back. A nil cell is NULL.
type DBResult struct {
	Columns []string    `json:"columns"`
	Rows    [][]*string `json:"rows"`
	More    bool        `json:"more"` // rows or parts of cells were left out
	Schema  []DBColumn  `json:"schema,omitempty"`
	Changed int64       `json:"changed"`
	Ms      int64       `json:"ms"`
}

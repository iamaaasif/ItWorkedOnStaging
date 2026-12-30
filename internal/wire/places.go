package wire

import (
	"errors"
	"strings"
)

// Looking through the files of a whole server, or of a running container.
// Nothing here writes.
const (
	OpPlaceList = "place.list"
	OpPlaceRead = "place.read"
	OpPlaceSize = "place.size"
	OpPlaceZip  = "place.zip"
)

// Place is a path on the server, or in a container if there is one.
type Place struct {
	Project   string `json:"project"`   // the Compose project of the container, if it has one
	Container string `json:"container"` // empty for the server itself
	Path      string `json:"path"`
}

func (p Place) Validate() error {
	if p.Container != "" && !ValidService(p.Container) || p.Project != "" && !ValidProject(p.Project) || p.Container == "" && p.Project != "" {
		return errors.New("that isn't the name of a container")
	}
	if len(p.Path) > 4096 || strings.ContainsRune(p.Path, 0) {
		return errors.New("that isn't a path")
	}
	return nil
}

type PlaceRead struct {
	Place
	Offset int64 `json:"offset"` // negative counts from the end
	Limit  int64 `json:"limit"`
}

// PlaceSize is what a download of a folder would hold.
type PlaceSize struct {
	Files int64 `json:"files"`
	Bytes int64 `json:"bytes"`
}

// MaxPlaceZip is the most that one download of a folder holds, before it is
// packed.
const MaxPlaceZip = 10 << 30

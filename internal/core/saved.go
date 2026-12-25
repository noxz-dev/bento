package core

import (
	"maps"
	"slices"
	"time"
)

// SavedData is a copy of the databases of an environment that others start
// from. It has an ID like an environment, so its databases carry the names of
// this installation and every driver can list and remove them.
type SavedData struct {
	ID        EnvID     `json:"id"`
	Name      string    `json:"name"`
	From      string    `json:"from"` // name of the environment it was saved from
	CreatedBy Identity  `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
	// Ready: the copy is complete. Until then nothing can start from it.
	Ready     bool                `json:"ready"`
	Databases map[string][]string `json:"databases"` // dependency -> databases in the copy
	// Volumes are the servers that ran inside the environment, by dependency. Their
	// data lies encrypted in the bucket, see VolumeKey.
	Volumes   map[string]SavedVolume `json:"volumes,omitempty"`
	Left      []string               `json:"left_out,omitempty"` // dependencies whose data is not in it
	SizeBytes int64                  `json:"size_bytes,omitempty"`
	Problem   string                 `json:"problem,omitempty"` // why the copy was given up

	// What the databases hold, as in Applied.
	Migrations  []FileHash `json:"migrations,omitempty"`
	MigratorPin Commit     `json:"migrator_pin,omitempty"`
}

// SavedVolume is the volume of a dedicated server.
type SavedVolume struct {
	Databases []string `json:"databases"`
	// Names is the environment whose names the databases and users in it carry.
	// Whoever loads the volume uses them as well: nobody else is on its server, and
	// not every engine can rename a database.
	Names EnvID  `json:"names"`
	Image string `json:"image"` // of the server that wrote it
}

// VolumePrefix is where the bucket keeps saved volumes.
const VolumePrefix = "volumes/"

func VolumeKey(saved EnvID, dependency string) string {
	return VolumePrefix + string(saved) + "/" + dependency
}

// Holds reports whether the copy has data for a dependency that runs in this
// mode. A database on a shared server cannot become a server, or the reverse.
func (d *SavedData) Holds(dependency string, mode Mode) (ok bool) {
	switch {
	case d == nil:
		return false
	case mode == ModeDedicated:
		_, ok = d.Volumes[dependency]
	default:
		_, ok = d.Databases[dependency]
	}
	return ok
}

// Dependencies are all whose data is in the copy.
func (d *SavedData) Dependencies() []string {
	out := slices.AppendSeq(slices.Collect(maps.Keys(d.Databases)), maps.Keys(d.Volumes))
	slices.Sort(out)
	return slices.Compact(out)
}

// SavedState says whether an environment can start from saved data.
type SavedState string

const (
	SavedReady  SavedState = "ready"
	SavedSaving SavedState = "saving"
	SavedFailed SavedState = "failed" // the copy is not complete and never will be
)

type SavedDataView struct {
	Name      string     `json:"name"`
	State     SavedState `json:"state"`
	Problem   string     `json:"problem,omitempty"`
	From      string     `json:"from"` // name of the environment it was saved from
	CreatedBy Identity   `json:"created_by"`
	CreatedAt time.Time  `json:"created_at"`
	SizeBytes int64      `json:"size_bytes,omitempty"`
	// Dependencies are those whose data is in it, and LeftOut the others of the
	// environment, which start empty.
	Dependencies []string `json:"dependencies"`
	LeftOut      []string `json:"left_out,omitempty"`
	// Environments load it when their data is reset.
	Environments []string `json:"environments"`
	Role         Role     `json:"role"` // of the caller: an editor may delete it
}

type SaveDataRequest struct {
	Name   string `json:"name"`
	DryRun bool   `json:"dry_run,omitempty"`
}

// ResetRequest says what a reset brings. Without a choice the environment gets
// what it started with.
type ResetRequest struct {
	Data    string `json:"data,omitempty"`  // name of saved data
	Empty   bool   `json:"empty,omitempty"` // start empty from now on
	Confirm bool   `json:"confirm,omitempty"`
	DryRun  bool   `json:"dry_run,omitempty"`
}

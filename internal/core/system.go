package core

import "time"

// SystemView is what an admin needs to keep an installation healthy.
type SystemView struct {
	Version   string    `json:"version"`
	Build     string    `json:"build"`    // SHA-256 of the control service's program
	Platform  string    `json:"platform"` // such as linux/amd64
	StartedAt time.Time `json:"started_at"`

	Hosts  []HostVersion `json:"hosts"`
	Alerts []Alert       `json:"alerts"` // that are out now
	// Notices are what bento cannot fix by itself and nobody is alerted about.
	Notices []Notice `json:"notices"`

	LastSnapshot *time.Time `json:"last_snapshot,omitempty"`
	SnapshotTo   string     `json:"snapshot_to"`
	KeyFile      string     `json:"key_file"`
	ConfigFile   string     `json:"config_file,omitempty"`
	CatalogFile  string     `json:"catalog_file"`
	// CertificateEnds is missing when bento speaks plain HTTP.
	CertificateEnds *time.Time `json:"certificate_ends,omitempty"`
	GitTokenEnds    *time.Time `json:"git_token_ends,omitempty"`
}

// VersionState compares the program of a runner with the control service's.
type VersionState string

const (
	VersionCurrent  VersionState = "current"
	VersionOutdated VersionState = "outdated"
	// VersionOther: built for another platform, so only the version can be compared.
	VersionOther   VersionState = "same_version"
	VersionUnknown VersionState = "unknown" // a runner from before builds were reported
)

type HostVersion struct {
	ID        HostID       `json:"id"`
	Version   string       `json:"version"`
	Build     string       `json:"build,omitempty"`
	Platform  string       `json:"platform,omitempty"`
	Docker    string       `json:"docker_version"`
	Connected bool         `json:"connected"`
	StartedAt time.Time    `json:"started_at"`
	State     VersionState `json:"state"`
	// CanUpdate: UpdateHost works for it now. Otherwise Manual says what to do.
	CanUpdate bool   `json:"can_update"`
	Manual    string `json:"manual,omitempty"`
	Problem   string `json:"problem,omitempty"` // why the last update is not in use
}

type Alert struct {
	Rule        string    `json:"rule"`
	Title       string    `json:"title"`
	Text        string    `json:"text,omitempty"`
	Since       time.Time `json:"since"`
	Environment string    `json:"environment,omitempty"`
	Delivered   bool      `json:"delivered"`
}

// Notice is something an admin should do.
type Notice struct {
	Kind  string `json:"kind"`  // "config", "restart", "certificate", "git-token", "secret", "key", "host-token", "catalog", "version"
	Level string `json:"level"` // "error", "warning" or "info"
	Title string `json:"title"`
	Text  string `json:"text,omitempty"`
}

// FileState is what became of the config and the catalog on disk.
type FileState struct {
	Path string
	// Error is why the files as they are now are not used.
	Error string
	Since time.Time
	// Restart names the settings whose new values count after a restart only.
	Restart []string
}

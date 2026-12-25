package core

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"regexp"
	"strings"
)

type (
	EnvID    string // short random ID, [a-z][a-z0-9]{5}, fixed at creation
	Commit   string // full commit hash
	RepoName string // repository name on the Git host
	HostID   string // runner host name
	Digest   string // sha256:...
)

var fullCommitRE = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// Full reports whether c is a whole hash. Images are tagged with it, so nothing
// shorter can run.
func (c Commit) Full() bool { return fullCommitRE.MatchString(string(c)) }

// ImageRef names the image that a pipeline pushed for a commit.
func ImageRef(image string, c Commit) string { return image + ":" + string(c) }

// SplitImage takes an image reference apart. A reference without a tag means latest.
func SplitImage(ref string) (repository, tag string, digest Digest) {
	ref, d, _ := strings.Cut(ref, "@")
	if i := strings.LastIndexByte(ref, ':'); i > strings.LastIndexByte(ref, '/') {
		return ref[:i], ref[i+1:], Digest(d)
	}
	return ref, "latest", Digest(d)
}

// ImageRepository is an image reference without its tag and digest.
func ImageRepository(ref string) string {
	repository, _, _ := SplitImage(ref)
	return repository
}

func (c Commit) Short() string {
	if len(c) > 7 {
		return string(c[:7])
	}
	return string(c)
}

const (
	MaxNameLen      = 30
	MainEnvName     = "main"       // bento's own baseline environment; reserved
	GateService     = "gate"       // reserved component name
	GateImage       = "bento-gate" // repository of the gate image; the tag is bento's version
	PlatformProject = "platform"

	// A service that can sleep is two containers. The one that callers reach has
	// the name of the service; these are added to it for the other and for what
	// the first one is.
	sleeperSuffix = "-sleeper"
	doorSuffix    = "-door"

	DefaultEnvPrefix = "env"

	// ReportDir is where a job leaves files that outlive it.
	ReportDir = "/bento/report"
	// EnvHeader tells a shared service the name of the environment it is asked about.
	EnvHeader = "X-Bento-Environment"
)

var (
	envNameRE       = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	componentNameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,40}$`)
	hostNameRE      = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,61}[a-z0-9])?$`)
	exposeNameRE    = regexp.MustCompile(`^[a-z][a-z0-9]{0,20}$`)
	nonNameRE       = regexp.MustCompile(`[^a-z0-9]+`)
)

func ValidateEnvName(name string) error {
	if len(name) > MaxNameLen || !envNameRE.MatchString(name) {
		return Errorf(ReasonInvalidName, "environment name %q must be 1-%d lowercase letters, digits and hyphens, and may not start or end with a hyphen", name, MaxNameLen)
	}
	if name == MainEnvName {
		return Errorf(ReasonInvalidName, "the name %q is reserved for the baseline environment", name)
	}
	return nil
}

func ValidateDataName(name string) error {
	if len(name) > MaxNameLen || !envNameRE.MatchString(name) {
		return Errorf(ReasonInvalidName, "the name of saved data, %q, must be 1-%d lowercase letters, digits and hyphens, and may not start or end with a hyphen", name, MaxNameLen)
	}
	return nil
}

// ValidateHostName checks the name of a runner host.
func ValidateHostName(name string) error {
	if !hostNameRE.MatchString(name) {
		return Errorf(ReasonInvalidRequest, "host name %q must be 1-63 lowercase letters, digits, dots and hyphens, and may not start or end with a dot or hyphen", name)
	}
	return nil
}

// Sleeper is the name inside the environment of the container that sleeps.
func Sleeper(service string) string { return service + sleeperSuffix }

// Door is the component whose container holds requests for a service that sleeps.
func Door(service string) string { return service + doorSuffix }

func ValidComponentName(name string) bool {
	return componentNameRE.MatchString(name) && name != GateService
}

// ValidExposeName forbids hyphens: the first hyphen in a hostname label always
// separates the expose name from the environment name.
func ValidExposeName(name string) bool { return exposeNameRE.MatchString(name) }

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:5]
}

// NameFromBranch derives an environment name from the last branch segment.
// suffixed forces the hash suffix, used when the plain name is taken by a different branch.
func NameFromBranch(branch string, suffixed bool) string {
	seg := branch[strings.LastIndex(branch, "/")+1:]
	name := strings.Trim(nonNameRE.ReplaceAllString(strings.ToLower(seg), "-"), "-")
	if name == "" || name == MainEnvName {
		suffixed = true
	}
	if len(name) > MaxNameLen {
		suffixed = true
	}
	if !suffixed {
		return name
	}
	return withHash(name, branch)
}

// NameFromBranchSet names an environment whose overrides use different branches.
func NameFromBranchSet(branches []string) string {
	base := NameFromBranch(branches[0], false)
	return withHash(base, strings.Join(branches, "\n"))
}

func withHash(name, key string) string {
	h := shortHash(key)
	if limit := MaxNameLen - len(h) - 1; len(name) > limit {
		name = strings.TrimRight(name[:limit], "-")
	}
	if name == "" {
		name = "env"
	}
	return name + "-" + h
}

// NewEnvID draws an ID from r, the seeded random source of the caller.
func NewEnvID(r io.Reader) (EnvID, error) {
	const letters, alnum = "abcdefghijklmnopqrstuvwxyz", "abcdefghijklmnopqrstuvwxyz0123456789"
	var b [6]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return "", fmt.Errorf("draw environment id: %w", err)
	}
	b[0] = letters[int(b[0])%len(letters)]
	for i := 1; i < len(b); i++ {
		b[i] = alnum[int(b[i])%len(alnum)]
	}
	return EnvID(b[:]), nil
}

// Naming builds every external resource name of one installation.
type Naming struct{ Prefix string }

func (n Naming) Project(name string, id EnvID) string {
	return n.Prefix + "-" + name + "-" + string(id)
}
func (n Naming) Database(id EnvID, db string) string { return n.Prefix + "_" + string(id) + "_" + db }
func (n Naming) User(id EnvID) string                { return n.Prefix + "_" + string(id) }
func (n Naming) Vhost(id EnvID) string               { return n.Prefix + "-" + string(id) }
func (n Naming) Platform() string                    { return n.Prefix + "-" + PlatformProject }

// DataVolume is the volume of a dedicated server, as its Compose file names it.
func DataVolume(dependency string) string { return dependency + "-data" }

// LogPrefix is the blob directory for logs and job reports of an environment.
func LogPrefix(name string, id EnvID) string { return name + "-" + string(id) }

// ParseID extracts the ID from a project, database, user or vhost name of this
// installation. ok is false for anything else, which the sweep must not touch.
func (n Naming) ParseID(resource string) (id EnvID, ok bool) {
	re := regexp.MustCompile(`^` + regexp.QuoteMeta(n.Prefix) + `(?:_([a-z][a-z0-9]{5})(?:_[a-z0-9_]+)?|-(?:[a-z0-9-]+-)?([a-z][a-z0-9]{5}))$`)
	m := re.FindStringSubmatch(resource)
	if m == nil {
		return "", false
	}
	return EnvID(m[1] + m[2]), true
}

func Hostname(expose, env, baseDomain string) string { return expose + "-" + env + "." + baseDomain }

var nonVarRE = regexp.MustCompile(`[^A-Za-z0-9_]`)

// ComposeVar is the host-side variable a Compose file references for one value.
// The file holds this name; the runner supplies the value at `docker compose` time.
func ComposeVar(service, name string) string {
	return "BENTO_" + nonVarRE.ReplaceAllString(service, "_") + "__" + name
}

package core

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"time"
)

type PullRequest struct {
	PRKey
	Title        string
	SourceBranch string // without refs/heads/
	TargetBranch string
	Head         Commit
	Draft        bool
	State        PRState
	MergeCommit  Commit // completed only
	Author       GitUser
	URL          string
	CreatedAt    time.Time
}

type GitUser struct {
	ID    string // unique name on the host, maybe a domain account
	Email string
	Name  string
}

type PRComment struct {
	ID        string // stable, unique per pull request
	ThreadID  string
	ParentID  string // the first comment of the thread, "" for that comment itself
	Author    GitUser
	Text      string
	CreatedAt time.Time
}

type StatusState string

const (
	StatusPending   StatusState = "pending"
	StatusSucceeded StatusState = "succeeded"
	StatusFailed    StatusState = "failed"
	// StatusNotApplicable takes a status back: there is nothing to say any more.
	StatusNotApplicable StatusState = "notApplicable"
)

// Names of the statuses on a pull request.
const (
	StatusEnvironment = "environment"
	StatusTests       = "tests"
)

type PRReport struct {
	Name    string      // of the status; "" is StatusEnvironment
	State   StatusState // "" leaves the status as it is and writes only the comment
	Summary string      // one line for the status
	URL     string
	Comment string // full Markdown body of the one updatable comment; the adapter adds nothing
}

type Comparison struct {
	Contains bool // head contains base
	Behind   int  // commits in base that head lacks
}

// Provider is the Git host. An error always means "unknown", never "empty".
// Unreachable or rejected tokens return ReasonGitUnavailable; a rejected token
// also matches errors.Is(err, ErrTokenRejected).
type Provider interface {
	ListPullRequests(ctx context.Context, repo RepoName) ([]PullRequest, error)
	GetPullRequest(ctx context.Context, key PRKey) (PullRequest, error)
	ParseWebhook(r *http.Request) (RepoName, error)
	ResolveRef(ctx context.Context, repo RepoName, branch string) (Commit, error) // ReasonRefNotFound
	DefaultBranch(ctx context.Context, repo RepoName) (string, error)
	// ReadFiles returns the files under dir (recursive) or the single file path, by
	// path from the root of the repository. A missing path is an empty map, not an error.
	ReadFiles(ctx context.Context, repo RepoName, at Commit, path string) (map[string][]byte, error)
	// ListHashes lists files under dir with content hashes, without downloading them.
	ListHashes(ctx context.Context, repo RepoName, at Commit, dir string) ([]FileHash, error)
	Compare(ctx context.Context, repo RepoName, base, head Commit) (Comparison, error)
	ListComments(ctx context.Context, key PRKey) ([]PRComment, error)
	Reply(ctx context.Context, key PRKey, threadID, text string) error // threadID "" starts a thread
	Report(ctx context.Context, key PRKey, r PRReport) error
	// Attach stores a file with a pull request and returns the address that a
	// comment shows it by. The token may lack the right to do this.
	Attach(ctx context.Context, key PRKey, name string, content []byte) (url string, err error)
}

var ErrTokenRejected = errors.New("token rejected")

// Registry answers which images exist. found is false only when the registry
// positively says the tag does not exist.
type Registry interface {
	Resolve(ctx context.Context, image, tag string) (d Digest, found bool, err error)
}

// Tenant is one environment's share of one server.
type Tenant struct {
	Env       EnvID
	Databases []string // declared names, sorted
	Password  string
}

type Tenancy struct { // what List finds
	Env       EnvID
	Resource  string // engine name, e.g. env_k3f9q2_app
	SizeBytes int64
}

// Driver manages tenants on one server, shared or dedicated. All calls are
// idempotent and converge after a crash halfway.
type Driver interface {
	Create(ctx context.Context, t Tenant) error // also sets the password if it differs
	Check(ctx context.Context) error            // server reachable with admin login
	Reset(ctx context.Context, t Tenant) error  // drop and recreate, empty
	Remove(ctx context.Context, env EnvID) error
	// Rotate sets a new password and closes the tenant's open connections.
	Rotate(ctx context.Context, t Tenant) error
	List(ctx context.Context) ([]Tenancy, error)
	// Outputs are the template values below the dependency's name, for example
	// "url", "app.url", "app.name", "user", "password". host is the fixed name
	// inside the environment.
	Outputs(host string, t Tenant) map[string]Value
	Close() error
}

// ErrNoCopy means that an engine has no way to copy data.
var ErrNoCopy = errors.New("the engine cannot copy data")

// Copier is a driver whose server can copy the data of a tenant.
type Copier interface {
	// Copy replaces everything that to has with a copy of what from has on the same
	// server. A database that from lacks is created empty. Nobody may write to from
	// meanwhile; its open connections are closed. It fails when from does not exist.
	Copy(ctx context.Context, from EnvID, to Tenant) error
}

// ServerTarget is how the control process reaches a server. Dial goes through a
// runner stream for dedicated servers, and is a plain dialer for shared ones.
type ServerTarget struct {
	Addr      func(port int) string
	Dial      func(ctx context.Context, network, addr string) (net.Conn, error)
	AdminUser string
	AdminPass string
	CA        []byte
	TLS       bool
}

type DriverFactory interface {
	Open(ctx context.Context, dep Dependency, target ServerTarget) (Driver, error)
}

type BlobInfo struct {
	Key     string
	ModTime time.Time
}

var ErrBlobNotFound = errors.New("blob not found")

type BlobStore interface {
	Put(ctx context.Context, key string, r io.Reader, size int64) error
	Get(ctx context.Context, key string) (io.ReadCloser, error) // ErrBlobNotFound
	List(ctx context.Context, prefix string) ([]BlobInfo, error)
	Delete(ctx context.Context, key string) error
}

type SecretInfo struct {
	Name      string    `json:"name"`
	Grants    []string  `json:"grants"` // components
	UpdatedAt time.Time `json:"updated_at,omitzero"`
	UpdatedBy string    `json:"updated_by"`

	// Missing: something uses the name, but nobody has set a value.
	Missing bool `json:"missing,omitempty"`
	// UsedBy are the components whose configuration names the secret, in the
	// central catalog or in an environment that exists. One that is not in Grants
	// cannot start.
	UsedBy       []string `json:"used_by"`
	Environments []string `json:"environments"` // whose components use it now
}

type SecretSource interface {
	// Generated returns the environment's credential of that name, creating it once.
	Generated(ctx context.Context, env EnvID, name string) (string, error)
	RotateGenerated(ctx context.Context, env EnvID) error // next Generated call returns new values
	DeleteGenerated(ctx context.Context, env EnvID) error
	// CopyGenerated replaces credentials of one environment by those of another
	// one: all below a prefix that ends with a slash, or the one of that name.
	CopyGenerated(ctx context.Context, from EnvID, fromPrefix string, to EnvID, toPrefix string) error
	// Named returns a secret for a component; ReasonSecretMissing if absent or not granted.
	Named(ctx context.Context, name, component string) (string, error)
	// NamedVersion changes whenever the value changes; "" if absent. Never the value.
	NamedVersion(ctx context.Context, name string) (string, error)
	SetNamed(ctx context.Context, name, value string, grants []string, actor string) error
	// GrantNamed changes who gets a secret and keeps its value.
	GrantNamed(ctx context.Context, name string, grants []string, actor string) error
	ListNamed(ctx context.Context) ([]SecretInfo, error)
	DeleteNamed(ctx context.Context, name string) error
}

// Authenticator decides who a browser or API request comes from.
type Authenticator interface {
	// Authenticate returns ok=false when the request carries no valid session.
	Authenticate(r *http.Request) (id Identity, ok bool, err error)
	// Challenge sends a browser to sign in and back to returnTo afterwards.
	Challenge(w http.ResponseWriter, r *http.Request, returnTo string)
	// Routes serves callbacks and sign-out below /auth/ on the control hostname,
	// and the hand-over of a session below /.bento/ on environment hostnames.
	Routes() http.Handler
}

// Notifier delivers alerts and messages to people.
type Notifier interface {
	Notify(ctx context.Context, n Notification) error // ErrNoChannel
}

// ErrNoChannel means that no configured channel reaches the receivers, so nothing was sent.
var ErrNoChannel = errors.New("no channel reaches the receivers of the message")

type Notification struct {
	Audience string // an environment name, or "" for the operators
	To       []string
	Subject  string
	Body     string
	Resolved bool
}

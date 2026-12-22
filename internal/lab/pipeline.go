package lab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"bento/internal/core"
)

// Pipeline says how the builds of one repository behave. The zero value builds
// at once and reports to Bento. A change also applies to builds that wait.
type Pipeline struct {
	Delay  time.Duration `json:"delay"`  // from the push to the image
	Fail   bool          `json:"fail"`   // ends without an image
	Silent bool          `json:"silent"` // does not tell Bento
}

type pipeline struct {
	Pipeline
	changed chan struct{} // closed when the settings are replaced
}

type BuildState string

const (
	BuildQueued    BuildState = "queued"
	BuildSucceeded BuildState = "succeeded"
	BuildFailed    BuildState = "failed"
	BuildNone      BuildState = "none" // the repository has no image
)

type Build struct {
	Repo    core.RepoName `json:"repository"`
	Branch  string        `json:"branch"`
	Commit  core.Commit   `json:"commit"`
	State   BuildState    `json:"state"`
	Image   string        `json:"image,omitempty"`
	Problem string        `json:"problem,omitempty"`
	Seconds float64       `json:"seconds,omitempty"`
	Hint    string        `json:"hint,omitempty"` // what Bento answered
}

type build struct {
	Build
	done chan struct{}
}

func (l *Lab) pipeline(repo core.RepoName) *pipeline { // the caller holds the lock
	p := l.pipelines[repo]
	if p == nil {
		p = &pipeline{changed: make(chan struct{})}
		l.pipelines[repo] = p
	}
	return p
}

// SetPipeline changes how a repository builds from now on. A build held back by
// a long Delay goes on when a shorter one is set.
func (l *Lab) SetPipeline(repo core.RepoName, p Pipeline) {
	l.mu.Lock()
	defer l.mu.Unlock()
	old := l.pipeline(repo)
	l.pipelines[repo] = &pipeline{Pipeline: p, changed: make(chan struct{})}
	close(old.changed)
}

// pushed queues the build of a new commit.
func (l *Lab) pushed(repo core.RepoName, branch string, commit core.Commit) {
	b := &build{Build: Build{Repo: repo, Branch: branch, Commit: commit, State: BuildQueued}, done: make(chan struct{})}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.branches[repo] == nil {
		l.branches[repo] = map[string]bool{}
	}
	l.branches[repo][branch] = true
	if l.ctx.Err() != nil {
		return
	}
	l.builds = append(l.builds, b)
	l.running.Go(func() { l.build(b) })
}

func (l *Lab) build(b *build) {
	start := time.Now()
	image, err := l.run(b.Build, start)
	l.mu.Lock()
	b.Image, b.Seconds, b.State = image, time.Since(start).Seconds(), BuildSucceeded
	silent := l.pipeline(b.Repo).Silent
	switch {
	case err != nil:
		b.State, b.Problem = BuildFailed, err.Error()
	case image == "":
		b.State = BuildNone
	}
	hint := b.Build
	l.mu.Unlock()
	l.log.Info("build "+string(hint.State), "repository", b.Repo, "branch", b.Branch, "commit", b.Commit.Short(), "seconds", hint.Seconds, "problem", hint.Problem)
	if hint.State != BuildNone && !silent && l.ctx.Err() == nil {
		answer := l.hint(hint)
		l.mu.Lock()
		b.Hint = answer
		l.mu.Unlock()
	}
	close(b.done)
}

// run does what the company's pipeline does: check out, compile, build the
// repository's Dockerfile, push. The compiler runs on this machine, where its
// cache is, and its output takes the place of the Dockerfile's build stage.
func (l *Lab) run(b Build, start time.Time) (string, error) {
	ctx := l.ctx
	if err := l.hold(ctx, b.Repo, start); err != nil {
		return "", err
	}
	select {
	case l.slots <- struct{}{}:
		defer func() { <-l.slots }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	files, err := l.checkout(ctx, b.Repo, b.Commit)
	if err != nil || files["Dockerfile"] == nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "bento-lab-build-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	source, binaries := filepath.Join(dir, "source"), filepath.Join(dir, "build")
	if err := os.Mkdir(binaries, 0o755); err != nil {
		return "", err
	}
	for name, content := range files {
		p := filepath.Join(source, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(p, content, 0o644); err != nil {
			return "", err
		}
	}
	env := []string{"CGO_ENABLED=0", "GOOS=linux", "GOARCH=" + l.arch, "GOWORK=off", "GOFLAGS="}
	if _, err := command(ctx, source, env, "go", "build", "-trimpath", "-ldflags", "-s -w", "-o", filepath.Join(binaries, string(b.Repo)), "."); err != nil {
		return "", err
	}
	name := l.Registry + "/" + registryPath + "/" + string(b.Repo)
	image := name + ":" + string(b.Commit)
	if _, err := docker(ctx, "build", "-q", "--provenance=false", "--build-context", "build="+binaries, "--label", label+"="+l.ID, "-t", image, source); err != nil {
		return "", err
	}
	if head, err := l.Host.Head(b.Repo, "main"); err == nil && head == b.Commit {
		if err := push(ctx, image, name+":main"); err != nil {
			return "", err
		}
	}
	return image, push(ctx, image, image)
}

// hold waits as long as the pipeline is told to, and fails if it has to.
func (l *Lab) hold(ctx context.Context, repo core.RepoName, start time.Time) error {
	for {
		l.mu.Lock()
		p := l.pipeline(repo)
		l.mu.Unlock()
		timer := time.NewTimer(time.Until(start.Add(p.Delay)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-p.changed:
			timer.Stop()
		case <-timer.C:
			if p.Fail {
				return errors.New("this pipeline was told to fail")
			}
			return nil
		}
	}
}

// checkout reads the repository, and waits while the Git host is down.
func (l *Lab) checkout(ctx context.Context, repo core.RepoName, at core.Commit) (map[string][]byte, error) {
	for {
		files, err := l.Files(ctx, repo, at)
		if err == nil || core.ReasonOf(err) != core.ReasonGitUnavailable {
			return files, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// Builds lists every build in the order of the pushes.
func (l *Lab) Builds() []Build {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Build, len(l.builds))
	for i, b := range l.builds {
		out[i] = b.Build
	}
	return out
}

// WaitBuild waits until the pipeline of a commit has ended, also when it failed.
func (l *Lab) WaitBuild(ctx context.Context, repo core.RepoName, commit core.Commit) (Build, error) {
	l.mu.Lock()
	var found *build
	for _, b := range l.builds {
		if b.Repo == repo && b.Commit == commit {
			found = b
		}
	}
	l.mu.Unlock()
	if found == nil {
		return Build{}, core.Errorf(core.ReasonNotFound, "%s has no build of commit %s", repo, commit)
	}
	select {
	case <-found.done:
	case <-ctx.Done():
		return Build{}, ctx.Err()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return found.Build, nil
}

// WaitBuilds waits for every build so far. A failed build is an error.
func (l *Lab) WaitBuilds(ctx context.Context) error {
	var errs []error
	for _, b := range l.Builds() {
		got, err := l.WaitBuild(ctx, b.Repo, b.Commit)
		if err != nil {
			return err
		}
		if got.State == BuildFailed {
			errs = append(errs, fmt.Errorf("build of %s at %s: %s", got.Repo, got.Commit.Short(), got.Problem))
		}
	}
	return errors.Join(errs...)
}

// ---- Bento ----------------------------------------------------------------------------

// SetPipelineToken gives a repository's pipeline its Bento token. Without one
// the pipeline does not call Bento, which then finds the image by itself.
func (l *Lab) SetPipelineToken(repo core.RepoName, token string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.tokens[repo] = token
}

// Connect creates a pipeline token for every repository with an admin's token.
func (l *Lab) Connect(ctx context.Context, admin string) error {
	for _, repo := range l.repos {
		var out core.TokenResponse
		if err := l.bento(ctx, admin, "/api/v1/tokens", core.TokenRequest{Kind: core.IdentityPipeline, ID: string(repo)}, &out); err != nil {
			return err
		}
		l.SetPipelineToken(repo, out.Token)
	}
	return nil
}

// hint is the last step of the pipeline. Its result never fails a build.
func (l *Lab) hint(b Build) string {
	l.mu.Lock()
	token := l.tokens[b.Repo]
	l.mu.Unlock()
	if token == "" {
		return "no token"
	}
	ctx, cancel := context.WithTimeout(l.ctx, 5*time.Second)
	defer cancel()
	err := l.bento(ctx, token, "/api/v1/images", map[string]any{
		"repository": b.Repo, "commit": b.Commit, "branch": b.Branch, "succeeded": b.State == BuildSucceeded,
	}, nil)
	if err != nil {
		return err.Error()
	}
	return "accepted"
}

// bento posts to Bento's API. The control hostname goes into the Host header, so
// it needs no DNS.
func (l *Lab) bento(ctx context.Context, token, path string, body, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+l.BentoAddr+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	_, port, _ := strings.Cut(l.BentoAddr, ":")
	req.Host = l.cfg.ControlHost + ":" + port
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	if res.StatusCode >= 300 {
		return fmt.Errorf("bento answered %d: %s", res.StatusCode, bytes.TrimSpace(answer))
	}
	if out != nil {
		return json.Unmarshal(answer, out)
	}
	return nil
}

package local

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"bento/internal/core"
	"bento/internal/provider/checkout"
	"bento/internal/runner"
)

// imageLabel marks the images that local mode built, with the host name of the
// environment they belong to, for people who look at their images. An image that
// somebody builds on top of one has it too, so nothing is removed by it.
const imageLabel = "bento.local"

func tagPrefix(env string) string { return "bento-local/" + env + "/" }

func output(ctx context.Context, d runner.Docker, args ...string) (string, error) {
	var out bytes.Buffer
	err := d.Run(ctx, runner.Command{Args: args, Stdout: &out})
	return strings.TrimSpace(out.String()), err
}

// checkDocker finds the usual reasons why nothing can start, before anything is built.
func checkDocker(ctx context.Context, d runner.Docker) error {
	if _, err := output(ctx, d, "version", "--format", "{{.Server.Version}}"); err != nil {
		return core.Wrap(core.ReasonInvalidRequest, err, "Docker does not answer; start it and repeat the command")
	}
	if _, err := output(ctx, d, "compose", "version", "--short"); err != nil {
		return core.Wrap(core.ReasonInvalidRequest, err, "docker compose is missing; install Docker Compose v2")
	}
	return nil
}

// endpoint is one Docker, told from another by either of its names: the ID is new
// after a reset, and one Docker can have several addresses.
type endpoint struct {
	ID   string `json:"id,omitempty"`
	Host string `json:"host,omitempty"`
}

func endpointOf(ctx context.Context, d runner.Docker) (endpoint, error) {
	var p endpoint
	var err, noHost error
	p.Host, noHost = output(ctx, d, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
	p.ID, err = output(ctx, d, "info", "--format", "{{.ID}}")
	return p, errors.Join(noHost, err)
}

func (p endpoint) same(q endpoint) bool { return p.ID == q.ID || p.Host == q.Host }

func dockerMemory(ctx context.Context, d runner.Docker) int64 {
	raw, err := output(ctx, d, "info", "--format", "{{.MemTotal}}")
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(raw, 10, 64)
	return n
}

// build builds one image from a checkout and returns its ID.
func build(ctx context.Context, d runner.Docker, progress io.Writer, host core.HostID, dir, tag string, b core.Build) (core.Digest, error) {
	inside := func(what, p string) (string, error) {
		if p = path.Clean(p); path.IsAbs(p) || p == ".." || strings.HasPrefix(p, "../") {
			return "", core.Errorf(core.ReasonCatalogInvalid, "build.%s %q must be a path inside the repository", what, p)
		}
		real, err := checkout.Resolve(dir, p)
		if err != nil && !errors.Is(err, fs.ErrNotExist) { // Docker says best what is missing
			return "", core.Wrap(core.ReasonCatalogInvalid, err, "build.%s %q", what, p)
		}
		if err == nil && !filepath.IsLocal(real) {
			return "", core.Errorf(core.ReasonCatalogInvalid, "build.%s %q is or goes through a link out of the repository %s; Bento builds only from files inside it", what, p, dir)
		}
		return filepath.Join(dir, filepath.FromSlash(p)), nil
	}
	file, err := inside("dockerfile", b.Dockerfile)
	if err != nil {
		return "", err
	}
	source, err := inside("context", b.Context)
	if err != nil {
		return "", err
	}
	args := []string{"build", "--file", file, "--tag", tag, "--label", imageLabel + "=" + string(host)}
	if b.Target != "" {
		args = append(args, "--target", b.Target)
	}
	for _, name := range slices.Sorted(maps.Keys(b.Args)) {
		args = append(args, "--build-arg", name+"="+b.Args[name])
	}
	// Docker's own builder has the name of the context. Another one, which a person
	// may have chosen, does not keep the image here.
	builder, err := output(ctx, d, "context", "show")
	if err != nil {
		return "", err
	}
	// Attestations hold the time of the build, which would make every image a new one.
	env := []string{"BUILDX_NO_DEFAULT_ATTESTATIONS=1", "BUILDX_BUILDER=" + builder, "DOCKER_BUILDKIT=1"}
	err = d.Run(ctx, runner.Command{Args: append(args, source), Env: env, Stdout: progress, Stderr: progress})
	if err != nil {
		return "", core.Wrap(core.ReasonImageBuildFailed, err, "docker build with %s failed", file)
	}
	id, err := output(ctx, d, "image", "inspect", "--format", "{{.Id}}", tag)
	if err != nil {
		return "", core.Wrap(core.ReasonImageBuildFailed, err, "the image of %s is not in Docker after the build", file)
	}
	if !strings.HasPrefix(id, "sha256:") {
		return "", core.Errorf(core.ReasonImageBuildFailed, "Docker gave the image of %s the ID %q", file, id)
	}
	return core.Digest(id), nil
}

// removeImages deletes images that were built for an environment, except keep:
// the ones in built, and whatever has a tag of the environment. An image that the
// person gave a name of their own stays. left are the ones that Docker still
// needs, with the reasons in err.
func removeImages(ctx context.Context, d runner.Docker, env string, built []core.Digest, keep map[core.Digest]bool) (left []core.Digest, err error) {
	raw, err := output(ctx, d, "image", "ls", "--all", "--no-trunc", "--format", "{{.ID}} {{.Repository}}:{{.Tag}}")
	if err != nil {
		return built, fmt.Errorf("list the images: %w", err)
	}
	ours, theirs := map[core.Digest][]string{}, map[core.Digest]bool{}
	for line := range strings.Lines(raw) {
		id, tag, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch id := core.Digest(id); {
		case strings.HasPrefix(tag, tagPrefix(env)) && !strings.HasSuffix(tag, ":<none>"):
			ours[id] = append(ours[id], tag)
		case !strings.HasSuffix(tag, ":<none>"):
			theirs[id] = true
		case slices.Contains(built, id) && ours[id] == nil:
			ours[id] = []string{} // there, without a name
		}
	}
	for _, id := range slices.Sorted(maps.Keys(ours)) {
		if keep[id] {
			continue
		}
		names := ours[id]
		if len(names) == 0 && !theirs[id] {
			names = []string{string(id)}
		}
		for _, name := range names {
			if _, problem := output(ctx, d, "image", "rm", name); problem != nil {
				left, err = append(left, id), errors.Join(err, fmt.Errorf("remove the built image %s: %w", name, problem))
			}
		}
	}
	return slices.Compact(left), err
}

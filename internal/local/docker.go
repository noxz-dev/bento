package local

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"bento/internal/core"
	"bento/internal/runner"
)

// imageLabel marks the images that local mode built, with the host name of the
// environment they belong to. Nothing without it is ever removed.
const imageLabel = "bento.local"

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

// removeImages deletes the images built for one environment, except keep. One
// that a container still uses stays, and goes the next time.
func removeImages(ctx context.Context, d runner.Docker, host core.HostID, keep map[core.Digest]bool) error {
	raw, err := output(ctx, d, "image", "ls", "--all", "--quiet", "--no-trunc", "--filter", "label="+imageLabel+"="+string(host))
	if err != nil {
		return fmt.Errorf("list the built images: %w", err)
	}
	ids := slices.Compact(slices.Sorted(strings.FieldsSeq(raw)))
	ids = slices.DeleteFunc(ids, func(id string) bool { return keep[core.Digest(id)] })
	for _, id := range ids {
		args := []string{"image", "rm", id}
		if keep == nil {
			args = []string{"image", "rm", "--force", id} // it may have two names
		}
		if _, err := output(ctx, d, args...); err != nil && keep == nil {
			return fmt.Errorf("remove the built image %s: %w", id, err)
		}
	}
	return nil
}

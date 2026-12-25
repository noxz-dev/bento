package runner

import (
	"archive/tar"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"

	"bento/internal/atomicfile"
	"bento/internal/build"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/registry"
)

const (
	labelGateHash = "bento.sha256"
	pullTimeout   = 15 * time.Minute
)

// images pulls what projects need, builds the gate's image and deletes what
// no project uses any more.
type images struct {
	docker     Docker
	registry   config.Registry
	version    string
	gateBinary string
	keepFile   string // the images of the last Fetch with Keep

	ctx   context.Context // life of the runner; a pull outlasts the callers that wait for it
	wg    *sync.WaitGroup
	pulls singleflight.Group // by image

	// use is held for reading from before a pull until its containers exist, so
	// that pruning does not see the image as unused in between. Pruning only tries
	// to lock it, so a reader may lock it again.
	use sync.RWMutex

	gateMu sync.Mutex
	gate   gateImage
}

type gateImage struct {
	id  string
	sum string // of the binary in it
}

// ensure makes the images of the services present. The caller releases them
// once its containers exist.
func (m *images) ensure(ctx context.Context, file composeFile, services []string) (release func(), err error) {
	m.use.RLock()
	defer func() {
		if err != nil {
			m.use.RUnlock()
		}
	}()
	need := map[string]bool{}
	for _, s := range services {
		need[file.services[s].image] = true
	}
	return m.use.RUnlock, m.fetch(ctx, slices.Sorted(maps.Keys(need)))
}

// Fetch does not hold a project's lock, because its jobs run meanwhile.
func (r *runner) Fetch(ctx context.Context, req core.FetchRequest) error {
	if req.Keep {
		if err := r.images.keep(req.Images); err != nil {
			return err
		}
	}
	r.images.use.RLock()
	defer r.images.use.RUnlock()
	return r.images.fetch(ctx, req.Images)
}

// fetch begins with the first images. One that fails does not keep the others away.
func (m *images) fetch(ctx context.Context, list []string) error {
	var g errgroup.Group
	g.SetLimit(3)
	for _, image := range list {
		g.Go(func() error { return m.share(ctx, image) })
	}
	return g.Wait()
}

// share waits until an image is present. All who ask for it at the same time
// share one pull, which goes on when one of them gives up.
func (m *images) share(ctx context.Context, image string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	done := make(chan error, 1)
	m.use.RLock()
	m.wg.Go(func() {
		defer m.use.RUnlock()
		_, err, _ := m.pulls.Do(image, func() (any, error) {
			ctx, cancel := context.WithTimeout(m.ctx, pullTimeout)
			defer cancel()
			return nil, m.have(ctx, image)
		})
		done <- err
	})
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *images) have(ctx context.Context, image string) error {
	if core.ImageRepository(image) == core.GateImage {
		return m.ensureGate(ctx, image)
	}
	if _, err := output(ctx, m.docker, "image", "inspect", "--format", "{{.Id}}", image); err == nil {
		return nil
	} else if !missing(err) {
		return core.Wrap(core.ReasonApplyFailed, err, "look for image %s", image)
	}
	if strings.HasPrefix(image, "sha256:") { // the ID of an image that was built here
		return core.Errorf(core.ReasonApplyFailed, "the local image %s does not exist any more; build it again", image)
	}
	return m.pull(ctx, image)
}

func (m *images) keep(list []string) error {
	raw, err := json.Marshal(list)
	if err != nil {
		return err
	}
	return atomicfile.Write(m.keepFile, raw, 0o600)
}

func (m *images) kept() (list []string) {
	raw, err := os.ReadFile(m.keepFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil {
		err = json.Unmarshal(raw, &list)
	}
	if err != nil {
		slog.Warn("the list of images to keep is not readable", "error", err)
	}
	return list
}

func (m *images) ours(image string) bool {
	return m.registry.URL != "" && strings.HasPrefix(image, strings.TrimSuffix(m.registry.URL, "/")+"/")
}

func (m *images) pull(ctx context.Context, image string) error {
	cmd := Command{Args: []string{"pull", "--quiet", image}, Stdout: io.Discard}
	if m.ours(image) {
		dir, err := m.login()
		if err != nil {
			return core.Wrap(core.ReasonRegistryUnavailable, err, "read the registry login")
		}
		if dir != "" {
			defer os.RemoveAll(dir)
			cmd.Env = []string{"DOCKER_CONFIG=" + dir, "DOCKER_CONTEXT="}
			// The user's docker context lives in the configuration that this one replaces.
			if os.Getenv("DOCKER_HOST") == "" {
				if host, err := output(ctx, m.docker, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}"); err == nil && host != "" {
					cmd.Env = append(cmd.Env, "DOCKER_HOST="+host)
				}
			}
		}
	}
	start := time.Now()
	if err := m.docker.Run(ctx, cmd); err != nil {
		reason := core.ReasonRegistryUnavailable
		if missing(err) || strings.Contains(err.Error(), "manifest unknown") {
			reason = core.ReasonApplyFailed
		}
		return core.Wrap(reason, err, "pull %s", image)
	}
	slog.Info("image pulled", "image", image, "took", time.Since(start).Round(time.Millisecond))
	return nil
}

// login writes the read-only registry login into a docker configuration of
// its own, so it never reaches the one of the user the runner runs as.
func (m *images) login() (dir string, err error) {
	token, err := config.Secret(m.registry.TokenFile, m.registry.TokenEnv)
	if err != nil || token == "" {
		return "", err
	}
	raw, err := json.Marshal(map[string]any{"auths": map[string]any{
		registry.LoginKey(m.registry.URL): map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte(m.registry.User + ":" + token))},
	}})
	if err != nil {
		return "", err
	}
	if dir, err = os.MkdirTemp("", "bento-registry-*"); err != nil { // mode 0700
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), raw, 0o600); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// ensureGate makes ref point to an image of this runner's own binary. ref names the
// control process's version, which may be one minor ahead of the runner's.
func (m *images) ensureGate(ctx context.Context, ref string) error {
	m.gateMu.Lock()
	defer m.gateMu.Unlock()
	if err := m.haveGate(ctx); err != nil {
		return err
	}
	// Another runner on this daemon may have built the same one.
	if have, err := m.gateAt(ctx, ref); err == nil && have.sum == m.gate.sum {
		return nil
	}
	if _, err := output(ctx, m.docker, "tag", m.gate.id, ref); err != nil {
		return core.Wrap(core.ReasonApplyFailed, err, "tag the gate image")
	}
	return nil
}

// haveGate needs m.gateMu.
func (m *images) haveGate(ctx context.Context) error {
	if m.gate.id != "" {
		// Someone may have removed it, such as another runner that prunes.
		if _, err := m.gateAt(ctx, m.gate.id); !missing(err) {
			return nil
		}
	}
	built, err := m.buildGate(ctx)
	if err != nil {
		return core.Wrap(core.ReasonApplyFailed, err, "build the gate image")
	}
	m.gate = built
	return nil
}

// neutral is an image that every host has, for containers that never start.
func (m *images) neutral(ctx context.Context) (string, error) {
	m.gateMu.Lock()
	defer m.gateMu.Unlock()
	if err := m.haveGate(ctx); err != nil {
		return "", err
	}
	return m.gate.id, nil
}

func (m *images) gateAt(ctx context.Context, ref string) (gateImage, error) {
	have, err := output(ctx, m.docker, "image", "inspect", "--format", `{{.Id}} {{index .Config.Labels "`+labelGateHash+`"}}`, ref)
	id, sum, _ := strings.Cut(have, " ")
	return gateImage{id, sum}, err
}

func (m *images) gateTag() string { return core.GateImage + ":" + build.Tag(m.version) }

var caBundles = []string{"/etc/ssl/certs/ca-certificates.crt", "/etc/pki/tls/certs/ca-bundle.crt", "/etc/ssl/cert.pem"}

func (m *images) buildGate(ctx context.Context) (built gateImage, err error) {
	var binary *os.File
	if m.gateBinary != "" {
		binary, err = os.Open(m.gateBinary)
	} else if runtime.GOOS == "linux" {
		binary, err = build.Open()
	} else {
		err = errors.New("the gate runs on linux and this runner does not; set GateBinary to a linux build of bento")
	}
	if err != nil {
		return built, err
	}
	defer binary.Close()
	info, err := binary.Stat()
	if err != nil {
		return built, err
	}
	sum, err := build.Sum(binary)
	if err != nil {
		return built, err
	}
	tag := m.gateTag()
	if have, err := m.gateAt(ctx, tag); err == nil && have.sum == sum {
		return have, nil
	}
	arch, err := output(ctx, m.docker, "version", "--format", "{{.Server.Arch}}")
	if err != nil {
		return built, err
	}
	if _, err := binary.Seek(0, io.SeekStart); err != nil {
		return built, err
	}
	// docker import needs no builder and no base image.
	r, w := io.Pipe()
	defer r.Close()
	go func() { w.CloseWithError(gateFiles(w, binary, info.Size())) }()
	err = m.docker.Run(ctx, Command{Args: []string{
		"import", "--platform", "linux/" + arch,
		"--change", `ENTRYPOINT ["/bento", "gate"]`, "--change", "USER 65532:65532",
		"--change", "LABEL " + labelGateHash + "=" + sum, "-", tag,
	}, Stdin: r, Stdout: io.Discard})
	if err != nil {
		return built, err
	}
	slog.Info("gate image built", "image", tag)
	return m.gateAt(ctx, tag)
}

func gateFiles(w io.Writer, binary io.Reader, size int64) error {
	t := tar.NewWriter(w)
	if err := t.WriteHeader(&tar.Header{Name: "bento", Mode: 0o755, Size: size, Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	if _, err := io.Copy(t, binary); err != nil {
		return err
	}
	// Shared services may be reached over TLS, and an empty image knows no authority.
	for _, path := range caBundles {
		if raw, err := os.ReadFile(path); err == nil {
			if err := t.WriteHeader(&tar.Header{Name: "etc/ssl/certs/ca-certificates.crt", Mode: 0o644, Size: int64(len(raw)), Typeflag: tar.TypeReg}); err != nil {
				return err
			}
			if _, err := t.Write(raw); err != nil {
				return err
			}
			break
		}
	}
	return t.Close()
}

// pruneGates deletes the gate images of earlier versions and those that lost
// their name to a newer build. Docker keeps those that a container still uses.
func (m *images) pruneGates(ctx context.Context, wanted map[string]bool) error {
	raw, err := output(ctx, m.docker, "image", "ls", "--all", "--no-trunc", "--filter", "label="+labelGateHash, "--format", "{{.Repository}}:{{.Tag}}\t{{.ID}}")
	if err != nil {
		return err
	}
	for line := range strings.Lines(raw) {
		ref, id, _ := strings.Cut(strings.TrimSpace(line), "\t")
		if ref == "<none>:<none>" {
			ref = id
		} else if core.ImageRepository(ref) != core.GateImage || ref == m.gateTag() || wanted[ref] {
			continue
		}
		if _, err := output(ctx, m.docker, "image", "rm", ref); err != nil {
			slog.Debug("gate image not removed", "image", ref, "error", err)
		}
	}
	return nil
}

// prune deletes gate images and images of the configured registry that no container and no
// stored project refers to and that control did not ask to keep. Others on the machine are
// none of bento's business.
func (m *images) prune(ctx context.Context, wanted map[string]bool) error {
	if !m.use.TryLock() {
		return nil // a pull is running; the next round prunes
	}
	defer m.use.Unlock()
	for _, image := range m.kept() {
		wanted[image] = true
	}
	if err := m.pruneGates(ctx, wanted); err != nil {
		return err
	}
	if m.registry.URL == "" {
		return nil
	}
	raw, err := output(ctx, m.docker, "image", "ls", "--no-trunc", "--digests", "--format", "{{.Repository}}\t{{.Tag}}\t{{.Digest}}\t{{.ID}}")
	if err != nil {
		return err
	}
	ids, err := output(ctx, m.docker, "ps", "--all", "--quiet", "--no-trunc")
	if err != nil {
		return err
	}
	list, err := inspect[container](ctx, m.docker, "container", strings.Fields(ids)...)
	if err != nil {
		return err
	}
	used := map[string]bool{}
	for _, c := range list {
		used[c.Image] = true
	}
	refs := map[string][]string{} // image ID -> references of the registry
	for line := range strings.Lines(raw) {
		f := strings.Split(strings.TrimSpace(line), "\t")
		if len(f) != 4 || !m.ours(f[0]) {
			continue
		}
		repo, tag, digest, id := f[0], f[1], f[2], f[3]
		ref := repo + "@" + digest
		if tag != "<none>" {
			ref = repo + ":" + tag
		} else if digest == "<none>" {
			continue
		}
		if wanted[ref] || wanted[repo+"@"+digest] {
			used[id] = true
		}
		refs[id] = append(refs[id], ref)
	}
	maps.DeleteFunc(refs, func(id string, _ []string) bool { return used[id] })
	for id, names := range refs {
		slices.Sort(names)
		if _, err := output(ctx, m.docker, append([]string{"image", "rm"}, slices.Compact(names)...)...); err != nil {
			slog.Warn("image not removed", "image", id, "error", err)
			continue
		}
		slog.Info("unused image removed", "image", fmt.Sprint(names))
	}
	return nil
}

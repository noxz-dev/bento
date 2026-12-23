package lab

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"bento/internal/core"
	"bento/internal/provider/fakehost"
)

const barePoll = 3 * time.Second

// ServeBare is a Git host for a platform of your own, without the shop: it
// answers Bento from the bare repositories (*.git) in a folder and picks up
// every push to them. The repositories stay on disk, so the host may restart.
// Pull requests do not survive that.
//
// All files of all commits are kept in memory. It is made for small repositories.
func ServeBare(ctx context.Context, root, addr, token string, log *slog.Logger) error {
	if token == "" {
		return errors.New("the Git host needs a token")
	}
	host := fakehost.New(token)
	if err := loadBare(ctx, host, root); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	log.Info("serving repositories", "folder", root, "address", listener.Addr().String())
	mux := http.NewServeMux()
	mux.Handle("/", host)
	// The control surface has no login, and people work with git here.
	mux.Handle("/control/", http.NotFoundHandler())
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	defer context.AfterFunc(ctx, func() { _ = server.Close() })()
	done := make(chan struct{})
	watch, stop := context.WithCancel(ctx)
	go func() {
		defer close(done)
		tick := time.NewTicker(barePoll)
		defer tick.Stop()
		for {
			select {
			case <-watch.Done():
				return
			case <-tick.C:
				if err := loadBare(watch, host, root); err != nil && watch.Err() == nil {
					log.Warn("the repositories cannot be read", "error", err)
				}
			}
		}
	}()
	err = server.Serve(listener)
	stop()
	<-done
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func loadBare(ctx context.Context, host *fakehost.Host, root string) error {
	dirs, err := filepath.Glob(filepath.Join(root, "*.git"))
	if err != nil {
		return err
	}
	if len(dirs) == 0 {
		return fmt.Errorf("%s has no repository (*.git)", root)
	}
	var errs []error
	for _, dir := range dirs {
		name := core.RepoName(strings.TrimSuffix(filepath.Base(dir), ".git"))
		if err := loadRepository(ctx, host, name, dir); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

func loadRepository(ctx context.Context, host *fakehost.Host, name core.RepoName, dir string) error {
	git := func(args ...string) (string, error) { return command(ctx, dir, nil, "git", args...) }
	refs, err := git("for-each-ref", "--format=%(objectname) %(refname:lstrip=2)", "refs/heads")
	if err != nil {
		return err
	}
	if refs == "" {
		return nil // nobody has pushed yet
	}
	s := fakehost.Snapshot{Branches: map[string]core.Commit{}}
	if s.Default, err = git("symbolic-ref", "--short", "HEAD"); err != nil {
		return err
	}
	for line := range strings.SplitSeq(refs, "\n") {
		id, branch, _ := strings.Cut(line, " ")
		s.Branches[branch] = core.Commit(id)
	}
	if s.Branches[s.Default] == "" {
		return fmt.Errorf("the default branch %s does not exist", s.Default)
	}
	seen := map[core.Commit]bool{}
	for _, head := range s.Branches {
		if seen[head] || host.Has(name, head) {
			continue
		}
		list, err := git("rev-list", "--parents", string(head))
		if err != nil {
			return err
		}
		for line := range strings.SplitSeq(list, "\n") {
			ids := strings.Fields(line)
			c := fakehost.SnapshotCommit{ID: core.Commit(ids[0])}
			if seen[c.ID] || host.Has(name, c.ID) {
				continue
			}
			seen[c.ID] = true
			for _, p := range ids[1:] {
				c.Parents = append(c.Parents, core.Commit(p))
			}
			if c.Files, err = filesAt(ctx, dir, ids[0]); err != nil {
				return err
			}
			s.Commits = append(s.Commits, c)
		}
	}
	host.Load(name, s)
	return nil
}

func filesAt(ctx context.Context, dir, commit string) (map[string][]byte, error) {
	tmp, err := os.MkdirTemp("", "bento-tree-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	// An index of its own, because a bare repository has none.
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	tree := filepath.Join(tmp, "tree")
	if err := os.Mkdir(tree, 0o700); err != nil {
		return nil, err
	}
	if _, err := command(ctx, dir, env, "git", "read-tree", commit); err != nil {
		return nil, err
	}
	if _, err := command(ctx, dir, env, "git", "--work-tree="+tree, "checkout-index", "-a"); err != nil {
		return nil, err
	}
	return readTree(tree)
}

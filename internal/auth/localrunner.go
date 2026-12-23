package auth

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"bento/internal/config"
	"bento/internal/core"
)

type localRunnerFile struct {
	Host core.HostID `json:"host"`
	Hash string      `json:"hash"`
}

func localRunnerPath(cfg *config.Config) string {
	return filepath.Join(cfg.DataDir, "local-runner.json")
}

// CreateLocalRunner gives the runner on the control server a host token without a
// join: bento install calls it before the control service has ever run. The hash
// waits in the data directory until AdoptLocalRunner reads it.
func CreateLocalRunner(cfg *config.Config, host core.HostID, rand io.Reader) (token string, err error) {
	secret, err := NewSecret(rand)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(localRunnerFile{Host: host, Hash: HashToken(secret)})
	if err != nil {
		return "", err
	}
	if err := leaveForService(localRunnerPath(cfg), raw); err != nil {
		return "", core.Wrap(core.ReasonInternal, err, "register the local runner in %s", cfg.DataDir)
	}
	return secret, nil
}

// AdoptLocalRunner stores the token that bento install left behind, if any. The
// control service calls it once at start, before it accepts runners. This host
// runs the shared servers: whoever can write to the data directory rules the
// installation anyway.
func AdoptLocalRunner(ctx context.Context, cfg *config.Config, store TokenStore) error {
	raw, err := os.ReadFile(localRunnerPath(cfg))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return core.Wrap(core.ReasonInternal, err, "read the local runner's registration")
	}
	var f localRunnerFile
	if err := json.Unmarshal(raw, &f); err != nil || f.Host == "" || len(f.Hash) != len(HashToken("")) {
		return core.Wrap(core.ReasonInternal, err, "the local runner's registration is damaged; run bento install again")
	}
	id := core.Identity{Kind: core.IdentityRunner, ID: string(f.Host)}
	now := time.Now()
	end := now.Add(core.HostTokenLife)
	tokenID := "local-" + f.Hash[:12]
	err = store.SaveToken(ctx, core.Token{ID: tokenID, Hash: f.Hash, Identity: id, Purpose: string(core.IdentityRunner), Platform: true, CreatedAt: now, ExpiresAt: &end})
	if err != nil {
		return err
	}
	t := &Tokens{store: store}
	err = t.deleteWhere(ctx, func(old core.Token) bool {
		return old.Purpose == string(core.IdentityRunner) && old.Identity.Same(id) && old.ID != tokenID
	})
	if err != nil {
		return err
	}
	return os.Remove(localRunnerPath(cfg))
}

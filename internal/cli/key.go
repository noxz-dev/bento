package cli

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"bento/internal/blob"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/secret"
	"bento/internal/store"
)

// secretRotateKey encrypts the stored secrets with a new key.
//
// The key file and the database cannot change in one step. So the file first
// holds both keys, then the database changes in one transaction, then the old key
// leaves the file. Bento can start after a crash at any point, and running the
// command again finishes the change.
func (c *call) secretRotateKey() error {
	c.confirmFlag()
	if _, err := c.parse(0, 0); err != nil {
		return err
	}
	if c.GOOS != "linux" {
		return advise("Run it on the server: ssh -t <server> sudo bento secret rotate-key", core.Errorf(core.ReasonInvalidRequest, "the key is on the server"))
	}
	if c.Euid != 0 {
		return advise("Run it with sudo.", core.Errorf(core.ReasonInvalidRequest, "the key file can be changed by root only"))
	}
	services, err := c.services()
	if err != nil {
		return err
	}
	services = slices.DeleteFunc(services, func(s service) bool { return s.name != "bento.service" })
	if len(services) == 0 {
		return core.Errorf(core.ReasonNotFound, "the control service is not installed on this machine")
	}
	cfg, err := config.Load(services[0].unit.Config)
	if err != nil {
		return err
	}
	keys, err := secret.LoadKeys(cfg.KeyFile, false)
	if err != nil {
		return err
	}
	db := databaseOf(cfg)
	if schema, err := store.SchemaVersion(db); err != nil {
		return fmt.Errorf("read the database: %w", err)
	} else if schema != store.LatestSchema() {
		return core.Errorf(core.ReasonConflict, "this program is not the bento that is installed; run %s secret rotate-key", services[0].unit.Binary)
	}

	unfinished := len(keys) > 1
	old := cfg.KeyFile + ".old-" + time.Now().UTC().Format("20060102-150405")
	if unfinished {
		c.say("%s holds more than one key. This encrypts every secret with the first one and removes the others from the file.", cfg.KeyFile)
	} else {
		c.say(`This encrypts every stored secret with a new key. The values stay the same, and environments keep running.
The dashboard is away for some seconds. Snapshots from before need the old key, which is kept in
%s.`, old)
	}
	if err := c.confirm("Change the key?"); err != nil {
		return err
	}
	if err := c.system("systemctl", "stop", "bento.service"); err != nil {
		return err
	}
	count, err := reseal(c, cfg, keys, old)
	if err := errors.Join(err, c.startServices(services)); err != nil {
		return err
	}
	c.say("%s encrypted with the new key, and Bento runs again. Back up %s now: without it nobody can read the secrets in a snapshot.", secretsAre(count), cfg.KeyFile)
	if !unfinished {
		c.say("Snapshots are kept for 31 days. Delete %s after that, and earlier if you do not need them.", old)
	}
	c.say("If the old key got into the wrong hands together with a copy of the database, change the values of the secrets as well.")
	return nil
}

func secretsAre(n int) string {
	if n == 1 {
		return "1 secret is"
	}
	return fmt.Sprintf("%d secrets are", n)
}

func reseal(c *call, cfg *config.Config, keys [][]byte, old string) (count int, err error) {
	st, err := store.Open(databaseOf(cfg))
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, st.Close()) }()
	before := keys
	if len(keys) == 1 {
		fresh, err := secret.NewKey()
		if err != nil {
			return 0, err
		}
		if err := secret.SaveKeys(old, keys...); err != nil {
			return 0, fmt.Errorf("keep the old key: %w", err)
		}
		keys = [][]byte{fresh, keys[0]}
		if err := secret.WriteKeys(cfg.KeyFile, keys...); err != nil {
			return 0, errors.Join(err, os.Remove(old))
		}
	}
	if count, err = secret.Reseal(c.ctx, st, keys, rand.Reader); err != nil {
		err = core.Wrap(core.ReasonInternal, err, "no secret was changed")
		if !bytes.Equal(before[0], keys[0]) { // the new key was never used
			err = errors.Join(err, secret.WriteKeys(cfg.KeyFile, before...), os.Remove(old))
		}
		return 0, err
	}
	if err := secret.WriteKeys(cfg.KeyFile, keys[0]); err != nil {
		return 0, fmt.Errorf("the secrets have the new key, but the old one is still in the key file; run the command again: %w", err)
	}
	// Without a last snapshot the service takes one at once, so the newest
	// snapshot soon fits the key.
	return count, errors.Join(st.SetKV(c.ctx, blob.LastSnapshotKey, nil), st.AppendEvent(c.ctx, core.Event{
		Type: "admin", Actor: core.SystemIdentity.String(), Message: "Changed the key of the stored secrets on the server",
	}))
}

// keyOf is the fingerprint of the key that writes, or nothing when it cannot be read.
func keyOf(cfg *config.Config) string {
	keys, err := secret.LoadKeys(cfg.KeyFile, false)
	if err != nil {
		return ""
	}
	return secret.Fingerprint(keys[0])
}

// checkKey refuses to bring back a database that the present key cannot read.
func (c *call) checkKey(b backup, services []service) error {
	i := slices.IndexFunc(services, func(s service) bool { return s.name == "bento.service" })
	if b.Key == "" || i < 0 {
		return nil
	}
	cfg, err := config.Load(services[i].unit.Config)
	if err != nil {
		return err
	}
	if now := keyOf(cfg); cmp.Or(now, b.Key) != b.Key {
		return advise(fmt.Sprintf("Put the key from before into %s first; bento secret rotate-key kept it beside that file.", cfg.KeyFile),
			core.Errorf(core.ReasonConflict, "the database of that version has another key than the present one"))
	}
	return nil
}

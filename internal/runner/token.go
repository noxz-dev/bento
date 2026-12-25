package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"bento/internal/atomicfile"
	"bento/internal/config"
	"bento/internal/protocol"
)

const (
	renewEvery = 24 * time.Hour
	renewCheck = time.Hour
	renewLimit = 30 * time.Second
)

// keepTokenFresh renews the host token every day, so a stolen copy of the file is
// of use for a short time only.
func (r *runner) keepTokenFresh(ctx context.Context) {
	for wait := time.Minute; ; wait = renewCheck { // first let the runner connect
		if !pause(ctx, wait) {
			return
		}
		if err := renewIfDue(ctx, r.opts.HTTPClient, r.opts.ControlURL, r.opts.TokenFile, time.Now()); err != nil && ctx.Err() == nil {
			slog.Warn("the host token was not renewed", "error", err, "retry_in", renewCheck)
		}
	}
}

// renewIfDue goes by the age of the file. One from the future, after a clock
// correction, counts as old.
func renewIfDue(ctx context.Context, client *http.Client, controlURL, file string, now time.Time) error {
	info, err := os.Stat(file)
	if err != nil {
		return err
	}
	if age := now.Sub(info.ModTime()); age >= 0 && age < renewEvery {
		return nil
	}
	if err := storable(file); err != nil {
		return err
	}
	token, err := config.Secret(file, "")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, renewLimit)
	defer cancel()
	var fresh protocol.RenewResponse
	if err := post(ctx, client, controlURL, protocol.RenewPath, token, protocol.RenewRequest{}, &fresh); err != nil {
		return err
	}
	if fresh.Token == "" {
		return errors.New("control sent no token")
	}
	if err := storeToken(file, fresh.Token); err != nil {
		return err // the present token goes on working
	}
	slog.Info("renewed the host token")
	if err := post(ctx, client, controlURL, protocol.RenewPath, fresh.Token, protocol.RenewRequest{Stored: true}, &protocol.RenewResponse{}); err != nil {
		slog.Warn("the old host token works until the next connection", "error", err)
	}
	return nil
}

// storeToken makes sure that the token survives a power cut, because control
// forgets the one before it.
func storeToken(file, token string) error {
	if err := atomicfile.Write(file, []byte(token+"\n"), 0o600); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(file))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// storable finds out whether a token can be written, before one is asked for.
func storable(file string) error {
	probe, err := os.CreateTemp(filepath.Dir(file), ".join-*")
	if err != nil {
		return fmt.Errorf("the host token cannot be stored: %w", err)
	}
	return errors.Join(probe.Close(), os.Remove(probe.Name()))
}

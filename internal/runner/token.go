package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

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
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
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
	fresh, err := renew(ctx, client, controlURL, token, protocol.RenewRequest{})
	if err != nil {
		return err
	}
	if fresh.Token == "" {
		return errors.New("control sent no token")
	}
	if err := writeFile(file, []byte(fresh.Token+"\n")); err != nil {
		return err // the present token goes on working
	}
	slog.Info("renewed the host token")
	if _, err := renew(ctx, client, controlURL, fresh.Token, protocol.RenewRequest{Stored: true}); err != nil {
		return fmt.Errorf("the new token is stored, but the old one works until the next connection: %w", err)
	}
	return nil
}

func renew(ctx context.Context, client *http.Client, controlURL, token string, in protocol.RenewRequest) (out protocol.RenewResponse, err error) {
	u, err := url.JoinPath(controlURL, protocol.RenewPath)
	if err != nil {
		return out, err
	}
	body, err := json.Marshal(in)
	if err != nil {
		return out, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return out, protocol.ResponseError(resp)
	}
	return out, json.NewDecoder(resp.Body).Decode(&out)
}

// storable finds out whether a token can be written, before one is asked for.
func storable(file string) error {
	probe, err := os.CreateTemp(filepath.Dir(file), ".join-*")
	if err != nil {
		return fmt.Errorf("the host token cannot be stored: %w", err)
	}
	return errors.Join(probe.Close(), os.Remove(probe.Name()))
}

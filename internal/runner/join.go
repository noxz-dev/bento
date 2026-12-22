package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"

	"bento/internal/core"
	"bento/internal/protocol"
)

// JoinOptions is what `bento runner join` needs.
type JoinOptions struct {
	ControlURL string
	Token      string // one-time
	HostID     core.HostID
	Platform   bool   // the host is set up to run the shared servers
	TokenFile  string // the host token is written here
	Insecure   bool
	HTTPClient *http.Client
}

// Join registers this host and stores its token.
func Join(ctx context.Context, o JoinOptions) error {
	if err := checkControlURL(o.ControlURL, o.Insecure); err != nil {
		return err
	}
	// The token can be spent only once, so the file has to work first.
	if err := os.MkdirAll(filepath.Dir(o.TokenFile), 0o700); err != nil {
		return err
	}
	probe, err := os.CreateTemp(filepath.Dir(o.TokenFile), ".join-*")
	if err != nil {
		return fmt.Errorf("the host token could not be stored: %w", err)
	}
	probe.Close()
	os.Remove(probe.Name())
	u, err := url.JoinPath(o.ControlURL, protocol.JoinPath)
	if err != nil {
		return err
	}
	body, err := json.Marshal(protocol.JoinRequest{Token: o.Token, Host: o.HostID, Platform: o.Platform})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := o.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return protocol.ResponseError(resp)
	}
	var out protocol.JoinResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return fmt.Errorf("read the answer: %w", err)
	}
	return writeFile(o.TokenFile, []byte(out.Token+"\n"))
}

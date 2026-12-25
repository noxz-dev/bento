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
	Token      string      // one-time
	HostID     core.HostID // empty: the one the token names
	Platform   bool        // refuse a token that is not for the platform host
	OwnLogin   bool        // the host has a registry login and needs none
	TokenFile  string      // the host token is written here
	Insecure   bool
	HTTPClient *http.Client
}

// Join registers this host, stores its token and returns what the control process
// told the host.
func Join(ctx context.Context, o JoinOptions) (out protocol.JoinResponse, err error) {
	if err := checkControlURL(o.ControlURL, o.Insecure); err != nil {
		return out, err
	}
	// The token can be spent only once, so the file has to work first.
	if err := os.MkdirAll(filepath.Dir(o.TokenFile), 0o700); err != nil {
		return out, err
	}
	if err := storable(o.TokenFile); err != nil {
		return out, err
	}
	in := protocol.JoinRequest{Token: o.Token, Host: o.HostID, Platform: o.Platform, OwnLogin: o.OwnLogin, Renews: true}
	if err := post(ctx, o.HTTPClient, o.ControlURL, protocol.JoinPath, "", in, &out); err != nil {
		return out, err
	}
	return out, storeToken(o.TokenFile, out.Token)
}

// post sends one request to the control process. hostToken is empty for a host
// that has none yet.
func post(ctx context.Context, client *http.Client, controlURL, path, hostToken string, in, out any) error {
	u, err := url.JoinPath(controlURL, path)
	if err != nil {
		return err
	}
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if hostToken != "" {
		req.Header.Set("Authorization", "Bearer "+hostToken)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return protocol.ResponseError(resp)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("read the answer: %w", err)
	}
	return nil
}

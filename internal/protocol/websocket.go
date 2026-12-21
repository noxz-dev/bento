package protocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"

	"github.com/coder/websocket"

	"bento/internal/core"
)

// WebSocketDialer returns the Dial of an Agent that reaches control over HTTP.
// The token is read for each attempt, so a new join takes effect at once.
func WebSocketDialer(controlURL, version string, token func() (string, error), client *http.Client) func(ctx context.Context, kind string) (net.Conn, error) {
	return func(ctx context.Context, kind string) (net.Conn, error) {
		tok, err := token()
		if err != nil {
			return nil, fmt.Errorf("read the host token: %w", err)
		}
		u, err := url.Parse(controlURL)
		if err != nil {
			return nil, err
		}
		u = u.JoinPath(ConnectPath)
		u.RawQuery = url.Values{"kind": {kind}}.Encode()
		c, resp, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{
			HTTPClient:      client,
			CompressionMode: websocket.CompressionDisabled,
			HTTPHeader:      http.Header{"Authorization": {"Bearer " + tok}, VersionHeader: {version}},
		})
		if err != nil {
			if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
				return nil, ResponseError(resp)
			}
			return nil, err
		}
		c.SetReadLimit(-1)
		// The session closes the socket; the dial context must not.
		return websocket.NetConn(context.WithoutCancel(ctx), c, websocket.MessageBinary), nil
	}
}

// ResponseError reads the core.Error of a refused HTTP request.
func ResponseError(resp *http.Response) error {
	var body struct {
		Error *core.Error `json:"error"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if json.Unmarshal(raw, &body) == nil && body.Error != nil {
		return body.Error
	}
	return errors.New("control answered " + resp.Status)
}

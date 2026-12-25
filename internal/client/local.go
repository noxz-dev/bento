package client

import (
	"context"
	"net/http"

	"bento/internal/core"
	"bento/internal/local/bundle"
)

// Bundle returns what a machine needs to run a part of the platform, with the
// versions of main or of the environment from.
func (c *Client) Bundle(ctx context.Context, from string) (bundle.Bundle, error) {
	return call[bundle.Bundle](ctx, c, http.MethodGet, "/local/bundle", query().str("from", from).Values, nil)
}

// TestToken returns a token for the platform's test identity.
func (c *Client) TestToken(ctx context.Context) (core.Login, error) {
	return call[core.Login](ctx, c, http.MethodPost, "/local/test-token", nil, nil)
}

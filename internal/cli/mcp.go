package cli

import (
	"context"
	"sync"
	"time"

	"bento/internal/client"
	"bento/internal/core"
	"bento/internal/mcp"
)

const (
	agentTokenTTL   = time.Hour
	agentTokenRenew = 10 * time.Minute
)

// mcp offers the tools under an identity of its own: an agent for which the
// person who is signed in is responsible. The agent never gets the person's token.
func (c *call) mcp() error {
	local := c.flags.Bool("local", false, "work on the environments of this machine instead of the server")
	if _, err := c.parse(0, 0); err != nil {
		return err
	}
	if *local {
		return LocalMCP(c.ctx, c.App)
	}
	server, token, err := c.connection()
	if err != nil {
		return err
	}
	me, err := client.New(server, token).Me(c.ctx)
	if err != nil {
		return err
	}
	switch me.Identity.Kind {
	case core.IdentityAgent:
	case core.IdentityUser:
		a := &agentToken{person: client.New(server, token), id: core.MCPAgentPrefix + me.Identity.ID}
		if _, err := a.get(c.ctx); err != nil {
			return err
		}
		defer a.revoke()
		token = a.get
	default:
		return core.Errorf(core.ReasonForbidden, "a token of kind %q cannot run the agent tools", me.Identity.Kind)
	}
	return mcp.Run(c.ctx, client.New(server, token), Version, c.In, c.Out)
}

// agentToken keeps a short-lived token of a stable agent identity, so the agent
// still owns the environments it created before a renewal.
type agentToken struct {
	person *client.Client
	id     string

	mu      sync.Mutex
	current core.TokenResponse
}

func (a *agentToken) get(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if e := a.current.Info.ExpiresAt; a.current.Token != "" && (e == nil || time.Until(*e) > agentTokenRenew) {
		return a.current.Token, nil
	}
	res, err := a.person.CreateToken(ctx, nobody, core.TokenRequest{Kind: core.IdentityAgent, ID: a.id, TTL: core.Duration(agentTokenTTL)})
	if err != nil {
		if e := a.current.Info.ExpiresAt; e != nil && time.Now().Before(*e) {
			return a.current.Token, nil // still good; try again with the next call
		}
		return "", err
	}
	a.current = res
	return res.Token, nil
}

func (a *agentToken) revoke() {
	a.mu.Lock()
	defer a.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = a.person.DeleteToken(ctx, nobody, a.current.Info.ID) // it expires by itself otherwise
}

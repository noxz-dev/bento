package pool

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"

	"bento/internal/core"
	"bento/internal/protocol"
)

var hostRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,61}[a-z0-9])?$`)

// Handler serves /runner/v1/*. A connection ends with the request's context,
// so the server's BaseContext must end at shutdown.
func (p *Pool) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+protocol.ConnectPath, p.connect)
	mux.HandleFunc("POST "+protocol.JoinPath, p.join)
	return mux
}

func (p *Pool) connect(w http.ResponseWriter, r *http.Request) {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	id, err := p.tokens(r.Context(), token)
	if err != nil {
		writeError(w, err)
		return
	}
	if id.Kind != core.IdentityRunner || id.ID == "" {
		writeError(w, core.Errorf(core.ReasonForbidden, "the token is not a host token"))
		return
	}
	stored, err := p.store.TokenByHash(r.Context(), HashToken(token))
	if err != nil {
		writeError(w, err)
		return
	}
	if err := protocol.CheckVersion(p.version, r.Header.Get(protocol.VersionHeader)); err != nil {
		writeError(w, err)
		return
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return // Accept has answered
	}
	c.SetReadLimit(-1)
	kind := r.URL.Query().Get("kind")
	// NetConn's context closes the socket, which ends the session.
	err = p.serve(r.Context(), core.HostID(id.ID), &stored.Platform, kind, websocket.NetConn(r.Context(), c, websocket.MessageBinary))
	slog.Info("runner connection ended", "host", id.ID, "kind", kind, "error", err)
}

func (p *Pool) join(w http.ResponseWriter, r *http.Request) {
	var req protocol.JoinRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, core.Wrap(core.ReasonInvalidRequest, err, "malformed request"))
		return
	}
	resp, err := p.exchange(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// HashToken is how the store keeps a token.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// exchange spends a one-time join token on a host token. A host that joins
// again gets a new token, and its old one stops working.
func (p *Pool) exchange(ctx context.Context, req protocol.JoinRequest) (protocol.JoinResponse, error) {
	var none protocol.JoinResponse
	if !hostRE.MatchString(string(req.Host)) {
		return none, core.Errorf(core.ReasonInvalidRequest, "host name %q must be lowercase letters, digits, dots and hyphens", req.Host)
	}
	refused := core.Errorf(core.ReasonUnauthorized, "the join token is not valid, was used or has expired")
	// One control process owns the store, so this lock makes the token one-time.
	p.joinMu.Lock()
	defer p.joinMu.Unlock()
	t, err := p.store.TokenByHash(ctx, HashToken(req.Token))
	if core.IsReason(err, core.ReasonNotFound) || core.IsReason(err, core.ReasonUnauthorized) {
		return none, refused
	} else if err != nil {
		return none, err
	}
	now := time.Now()
	if t.Purpose != "join" || (t.ExpiresAt != nil && now.After(*t.ExpiresAt)) {
		return none, refused
	}
	if t.Identity.ID != "" && t.Identity.ID != string(req.Host) {
		return none, core.Errorf(core.ReasonForbidden, "the join token is for host %q", t.Identity.ID)
	}
	if req.Platform && !t.Platform {
		return none, core.Errorf(core.ReasonForbidden, "the join token is not for the platform host; an admin has to create one with --platform")
	} else if !req.Platform && t.Platform {
		return none, core.Errorf(core.ReasonForbidden, "the join token is for the platform host; join with --platform")
	}
	all, err := p.store.Tokens(ctx)
	if err != nil {
		return none, err
	}
	identity := core.Identity{Kind: core.IdentityRunner, ID: string(req.Host)}
	mine := func(old core.Token) bool { return old.Purpose == "runner" && old.Identity.Same(identity) }
	if t.Identity.ID == "" {
		// Whoever holds such a token could otherwise take over any host.
		hosts, err := p.store.Hosts(ctx)
		if err != nil {
			return none, err
		}
		if slices.ContainsFunc(all, mine) || slices.ContainsFunc(hosts, func(h core.Host) bool { return h.ID == req.Host }) {
			return none, core.Errorf(core.ReasonForbidden, "host %q exists already; to join it again, an admin has to create a join token for that name", req.Host)
		}
	}
	raw := make([]byte, 40)
	if _, err := io.ReadFull(p.Rand, raw); err != nil {
		return none, fmt.Errorf("draw a token: %w", err)
	}
	token := "bento_host_" + hex.EncodeToString(raw[8:])
	// Spent first: a crash after this line costs a new join token, never a reusable one.
	if err := p.store.DeleteToken(ctx, t.ID); err != nil {
		return none, err
	}
	for _, old := range all {
		if mine(old) {
			if err := p.store.DeleteToken(ctx, old.ID); err != nil {
				return none, err
			}
		}
	}
	err = p.store.SaveToken(ctx, core.Token{
		ID: "host-" + hex.EncodeToString(raw[:8]), Hash: HashToken(token), Identity: identity, Purpose: "runner", Platform: t.Platform, CreatedAt: now,
	})
	if err != nil {
		return none, err
	}
	p.Disconnect(req.Host)
	return protocol.JoinResponse{Host: req.Host, Token: token}, nil
}

func writeError(w http.ResponseWriter, err error) {
	e, ok := errors.AsType[*core.Error](err)
	if !ok {
		slog.Error("runner endpoint failed", "error", err)
		e = core.Errorf(core.ReasonInternal, "internal error")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.Reason.Info().HTTP)
	json.NewEncoder(w).Encode(map[string]*core.Error{"error": e})
}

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
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"

	"bento/internal/core"
	"bento/internal/protocol"
	"bento/internal/urls"
)

var hostRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,61}[a-z0-9])?$`)

// Handler serves /runner/v1/*. A connection ends with the request's context,
// so the server's BaseContext must end at shutdown.
func (p *Pool) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+protocol.ConnectPath, p.connect)
	mux.HandleFunc("POST "+protocol.JoinPath, p.join)
	mux.HandleFunc("POST "+protocol.RenewPath, p.renew)
	mux.HandleFunc("GET "+protocol.ProgramPath, p.program)
	return mux
}

func (p *Pool) connect(w http.ResponseWriter, r *http.Request) {
	stored, err := p.caller(r)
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
	err = p.serve(r.Context(), core.HostID(stored.Identity.ID), &stored.Platform, kind, websocket.NetConn(r.Context(), c, websocket.MessageBinary))
	slog.Info("runner connection ended", "host", stored.Identity.ID, "kind", kind, "error", err)
}

// caller finds the token of the host that calls. Its use shows that the host has
// stored it, which ends the tokens it had before.
func (p *Pool) caller(r *http.Request) (core.Token, error) {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	id, err := p.tokens(r.Context(), token)
	if err != nil {
		return core.Token{}, err
	}
	if id.Kind != core.IdentityRunner || id.ID == "" {
		return core.Token{}, core.Errorf(core.ReasonForbidden, "the token is not a host token")
	}
	p.joinMu.Lock()
	defer p.joinMu.Unlock()
	t, err := p.store.TokenByHash(r.Context(), HashToken(token))
	if core.IsReason(err, core.ReasonNotFound) {
		return t, core.Errorf(core.ReasonUnauthorized, "the host token is not valid")
	}
	if err != nil {
		return t, err
	}
	return t, p.dropTokens(r.Context(), t.Identity, func(other core.Token) bool { return other.CreatedAt.Before(t.CreatedAt) })
}

// dropTokens deletes tokens of one host. The caller holds joinMu.
func (p *Pool) dropTokens(ctx context.Context, host core.Identity, match func(core.Token) bool) error {
	all, err := p.store.Tokens(ctx)
	if err != nil {
		return err
	}
	for _, t := range all {
		if t.Purpose != "runner" || !t.Identity.Same(host) || !match(t) {
			continue
		}
		if err := p.store.DeleteToken(ctx, t.ID); err != nil && !core.IsReason(err, core.ReasonNotFound) {
			return err
		}
	}
	return nil
}

// renew gives a host a new token. The present one works until the host uses the
// new one, so an answer that gets lost does not lock the host out.
func (p *Pool) renew(w http.ResponseWriter, r *http.Request) {
	var req protocol.RenewRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, core.Wrap(core.ReasonInvalidRequest, err, "malformed request"))
		return
	}
	present, err := p.caller(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var resp protocol.RenewResponse
	if !req.Stored {
		if resp.Token, err = p.nextToken(r.Context(), present); err != nil {
			writeError(w, err)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(resp)
}

func (p *Pool) nextToken(ctx context.Context, present core.Token) (string, error) {
	p.joinMu.Lock()
	defer p.joinMu.Unlock()
	// The host may have joined again or been removed in the meantime.
	if _, err := p.store.TokenByHash(ctx, present.Hash); err != nil {
		return "", core.Errorf(core.ReasonUnauthorized, "the host token is not valid")
	}
	// Tokens that were given out and never used.
	if err := p.dropTokens(ctx, present.Identity, func(t core.Token) bool { return t.ID != present.ID }); err != nil {
		return "", err
	}
	// The order of the tokens decides which one ends, also when the clock was set back.
	now := time.Now()
	if first := present.CreatedAt.Add(time.Millisecond); now.Before(first) {
		now = first
	}
	return p.newToken(ctx, present.Identity, present.Platform, now, true)
}

func (p *Pool) newToken(ctx context.Context, host core.Identity, platform bool, now time.Time, expires bool) (string, error) {
	raw := make([]byte, 40)
	if _, err := io.ReadFull(p.Rand, raw); err != nil {
		return "", fmt.Errorf("draw a token: %w", err)
	}
	token := "bento_host_" + hex.EncodeToString(raw[8:])
	t := core.Token{
		ID: "host-" + hex.EncodeToString(raw[:8]), Hash: HashToken(token), Identity: host, Purpose: "runner", Platform: platform, CreatedAt: now,
	}
	if expires {
		end := now.Add(core.HostTokenLife)
		t.ExpiresAt = &end
	}
	return token, p.store.SaveToken(ctx, t)
}

// program sends the running program to a host that has a token.
func (p *Pool) program(w http.ResponseWriter, r *http.Request) {
	stored, err := p.caller(r)
	if err != nil {
		writeError(w, err)
		return
	}
	platform := r.URL.Query().Get("platform")
	if p.Program == nil {
		writeError(w, core.Errorf(core.ReasonNotFound, "this control service hands out no program"))
		return
	}
	f, ok, err := p.Program(platform)
	if err != nil {
		writeError(w, core.Wrap(core.ReasonInternal, err, "read the program"))
		return
	}
	if !ok {
		writeError(w, core.Errorf(core.ReasonNotFound, "the control service has no program for %s", platform))
		return
	}
	defer f.Close()
	slog.Info("sending the program to a runner", "host", stored.Identity.ID)
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "", time.Time{}, f)
}

func (p *Pool) join(w http.ResponseWriter, r *http.Request) {
	var req protocol.JoinRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, core.Wrap(core.ReasonInvalidRequest, err, "malformed request"))
		return
	}
	resp, err := p.exchange(r.Context(), req, private(r))
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(resp)
}

// private reports whether nobody on a network can read the answer: it is
// encrypted, or it stays on this machine. A proxy on this machine names itself or
// asks for the public host name.
func private(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	for _, name := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "Via"} {
		if r.Header.Get(name) != "" {
			return false
		}
	}
	from, _, _ := net.SplitHostPort(r.RemoteAddr)
	to, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		to = r.Host
	}
	return urls.OwnMachine(from) && urls.OwnMachine(to)
}

// HashToken is how the store keeps a token.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// exchange spends a one-time join token on a host token. A host that joins
// again gets a new token, and its old one stops working.
func (p *Pool) exchange(ctx context.Context, req protocol.JoinRequest, private bool) (protocol.JoinResponse, error) {
	var none protocol.JoinResponse
	if req.Host != "" && !hostRE.MatchString(string(req.Host)) {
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
	if req.Host == "" {
		req.Host = core.HostID(t.Identity.ID)
	}
	if !hostRE.MatchString(string(req.Host)) {
		return none, core.Errorf(core.ReasonInvalidRequest, "the join token names no host; give the name with --host")
	}
	if t.Identity.ID != "" && t.Identity.ID != string(req.Host) {
		return none, core.Errorf(core.ReasonForbidden, "the join token is for host %q", t.Identity.ID)
	}
	if req.Platform && !t.Platform {
		return none, core.Errorf(core.ReasonForbidden, "the join token is not for the platform host; an admin has to create one with --platform")
	}
	settings, err := p.settings(req, private)
	if err != nil {
		return none, err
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
	// Spent first: a crash after this line costs a new join token, never a reusable one.
	if err := p.store.DeleteToken(ctx, t.ID); err != nil {
		return none, err
	}
	if err := p.dropTokens(ctx, identity, func(core.Token) bool { return true }); err != nil {
		return none, err
	}
	token, err := p.newToken(ctx, identity, t.Platform, now, req.Renews)
	if err != nil {
		return none, err
	}
	p.Disconnect(req.Host)
	return protocol.JoinResponse{Host: req.Host, Token: token, Platform: t.Platform, HostSettings: settings}, nil
}

// settings is asked before the token is spent, so a refusal costs nothing.
func (p *Pool) settings(req protocol.JoinRequest, private bool) (protocol.HostSettings, error) {
	if p.Settings == nil {
		return protocol.HostSettings{}, nil
	}
	s, err := p.Settings()
	if err != nil {
		return s, err
	}
	if req.OwnLogin {
		s.Registry.User, s.Registry.Password = "", ""
	}
	if s.Registry.Password != "" && !private {
		return protocol.HostSettings{}, core.Errorf(core.ReasonInvalidRequest, "this request reached Bento without encryption, so the registry login is not sent; use https, or give the host its own login with --registry-token-file")
	}
	return s, nil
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

package auth

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
	"golang.org/x/time/rate"

	"bento/internal/core"
)

const (
	// PurposeInvite marks the one-time token of a link that lets a person choose a password.
	PurposeInvite = "invite"
	InviteTTL     = 7 * 24 * time.Hour

	// The record of a person is checked on every request, so a long session does
	// not outlive a block.
	passwordSessionTTL = 7 * 24 * time.Hour

	minPassword = 12
	maxPassword = 256

	// OWASP's parameters for Argon2id.
	argonMemory  = 19 * 1024 // KiB
	argonTime    = 2
	argonThreads = 1
	argonKey     = 32

	maxWatched = 10_000
)

// passwords signs people in who have no provider to do it: with an e-mail address
// and a password that they chose through a link from an admin.
type passwords struct {
	*Service
	// hashing bounds the memory that sign-ins can take together.
	hashing chan struct{}
	nobody  string // a hash to compare with when there is no such person

	mu    sync.Mutex
	tries map[string]*rate.Limiter
}

func newPasswords(s *Service) (*passwords, error) {
	p := &passwords{Service: s, hashing: make(chan struct{}, 4), tries: map[string]*rate.Limiter{}}
	var err error
	p.nobody, err = hashPassword(s.rand, "nobody has this password")
	return p, err
}

func hashPassword(random io.Reader, password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := io.ReadFull(random, salt); err != nil {
		return "", core.Wrap(core.ReasonInternal, err, "draw a salt")
	}
	key := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKey)
	enc := base64.RawStdEncoding.EncodeToString
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemory, argonTime, argonThreads, enc(salt), enc(key)), nil
}

func checkPassword(hash, password string) bool {
	parts := strings.Split(hash, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var memory, passes uint32
	var threads uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memory, &passes, &threads); err != nil || passes == 0 || threads == 0 {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[4])
	want, err2 := base64.RawStdEncoding.DecodeString(parts[5])
	if err1 != nil || err2 != nil || len(want) == 0 {
		return false
	}
	got := argon2.IDKey([]byte(password), salt, passes, memory, threads, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// slot waits for a turn to compute a hash.
func (p *passwords) slot(ctx context.Context) (func(), error) {
	select {
	case p.hashing <- struct{}{}:
		return func() { <-p.hashing }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// try counts an attempt. One address gets few for one person; all addresses
// together get more, so that a stranger cannot easily lock a person out.
func (p *passwords) try(person, address string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.tries) > maxWatched {
		for k, l := range p.tries {
			if l.Tokens() >= float64(l.Burst()) {
				delete(p.tries, k)
			}
		}
	}
	ok := true
	for key, burst := range map[string]int{person + "\x00" + address: 6, person: 60, "\x00" + address: 60} {
		l := p.tries[key]
		if l == nil {
			l = rate.NewLimiter(rate.Every(20*time.Second), burst)
			p.tries[key] = l
		}
		ok = l.Allow() && ok
	}
	return ok
}

func (p *passwords) register(mux *http.ServeMux) {
	mux.HandleFunc("POST /auth/login", p.enter)
	mux.HandleFunc("GET /auth/invite", p.showInvite)
	mux.HandleFunc("POST /auth/invite", p.acceptInvite)
	mux.HandleFunc("GET /auth/password", p.showChange)
	mux.HandleFunc("POST /auth/password", p.change)
}

func (p *passwords) begin(w http.ResponseWriter, r *http.Request, returnTo string) {
	p.signInPage(w, r, http.StatusUnauthorized, "", returnTo, "")
}

func (p *passwords) signInPage(w http.ResponseWriter, r *http.Request, status int, email, returnTo, problem string) {
	// The answer to the form may lead on to the environment the person came from.
	var targets []string
	if next, err := url.Parse(returnTo); err == nil && next.Path == "/auth/env" {
		if env, ok := p.ReturnTo(r, next.Query().Get("return_to")); ok {
			targets = []string{p.URL(r, env.Hostname(), "")}
		}
	}
	WritePage(w, status, Page{
		formTargets: targets,
		Title:       "Sign in to Bento",
		Lead:        "With your e-mail address and the password that you chose.",
		Form: &Form{Action: "/auth/login", Button: "Sign in", Error: problem, Fields: map[string]string{"next": returnTo}, Inputs: []Input{
			{Name: "email", Label: "E-mail", Type: "text", Value: email, Autocomplete: "username"},
			{Name: "password", Label: "Password", Type: "password", Autocomplete: "current-password"},
		}},
		Foot: "No password yet, or forgotten? Open the one-time link that bento install printed, or ask an admin for one. Admins get a new link on the server with bento admin-link.",
	})
}

func (p *passwords) enter(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	email := strings.ToLower(strings.TrimSpace(r.PostFormValue("email")))
	password := r.PostFormValue("password")
	next := p.safeReturn(r, r.PostFormValue("next"))
	address, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		address = r.RemoteAddr
	}
	if len(email) > 320 || !p.try(email, address) {
		p.signInPage(w, r, http.StatusTooManyRequests, email, next, "Too many attempts. Wait a minute and try again.")
		return
	}
	u, ok, err := p.verify(r.Context(), email, password)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	if !ok || u.Blocked && !FixedAdmin(p.cfg, u.ID) {
		p.log.InfoContext(r.Context(), "sign-in refused", "user", email, "from", address)
		p.signInPage(w, r, http.StatusUnauthorized, email, next, "The e-mail address or the password is not right.")
		return
	}
	p.openSession(w, r, core.Identity{Kind: core.IdentityUser, ID: u.ID, Name: u.Name}, passwordSessionTTL, next)
}

// verify takes the same time whether or not the person exists.
func (p *passwords) verify(ctx context.Context, id, password string) (core.User, bool, error) {
	u, err := p.people.User(ctx, id)
	if err != nil && !core.IsReason(err, core.ReasonNotFound) {
		return u, false, err
	}
	hash := u.Password
	if hash == "" {
		hash = p.nobody
	}
	done, err := p.slot(ctx)
	if err != nil {
		return u, false, err
	}
	defer done()
	ok := len(password) <= maxPassword*4 && checkPassword(hash, password)
	return u, ok && u.Password != "", nil
}

// ---- choosing a password --------------------------------------------------------

func choose(action, button, problem string, person string, fields map[string]string, first ...Input) *Form {
	return &Form{Action: action, Button: button, Error: problem, Fields: fields, Inputs: append(append([]Input{
		{Name: "username", Type: "text", Value: person, Label: "E-mail", Autocomplete: "username", ReadOnly: true},
	}, first...),
		Input{Name: "password", Label: "New password", Type: "password", Autocomplete: "new-password", Hint: fmt.Sprintf("At least %d characters.", minPassword)},
		Input{Name: "again", Label: "The same again", Type: "password", Autocomplete: "new-password"},
	)}
}

func badPassword(r *http.Request) string {
	password := r.PostFormValue("password")
	switch n := utf8.RuneCountInString(password); {
	case n < minPassword:
		return fmt.Sprintf("The password needs at least %d characters.", minPassword)
	case n > maxPassword:
		return fmt.Sprintf("The password can have at most %d characters.", maxPassword)
	case password != r.PostFormValue("again"):
		return "The two passwords are not the same."
	}
	return ""
}

var usedInvite = Page{Title: "This link does not work any more", Lead: "It was used already, a newer one replaced it, or it is too old.",
	Text: "Ask an admin of Bento for a new link.", Links: []Link{{Text: "Sign in", URL: "/auth/login"}}}

// Opening the link uses nothing up, because chat clients preview links.
func (p *passwords) showInvite(w http.ResponseWriter, r *http.Request) {
	p.invitePage(w, r, r.URL.Query().Get("token"), http.StatusOK, "")
}

func (p *passwords) invitePage(w http.ResponseWriter, r *http.Request, token string, status int, problem string) {
	tok, ok, err := p.find(r.Context(), token, []string{PurposeInvite})
	if err != nil {
		p.fail(w, r, err)
		return
	}
	if !ok {
		WritePage(w, http.StatusUnauthorized, usedInvite)
		return
	}
	WritePage(w, status, Page{Title: "Choose a password for Bento", Lead: "You will sign in with your e-mail address and this password.",
		Form: choose("/auth/invite", "Save and sign in", problem, tok.Identity.ID, map[string]string{"token": token})})
}

func (p *passwords) acceptInvite(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	token := r.PostFormValue("token")
	if problem := badPassword(r); problem != "" {
		p.invitePage(w, r, token, http.StatusBadRequest, problem)
		return
	}
	tok, ok, err := p.find(r.Context(), token, []string{PurposeInvite})
	if err == nil && ok {
		tok, ok, err = p.Tokens.redeem(r.Context(), token, PurposeInvite)
	}
	if err != nil {
		p.fail(w, r, err)
		return
	}
	if !ok {
		WritePage(w, http.StatusUnauthorized, usedInvite)
		return
	}
	p.save(w, r, tok.Identity, "/")
}

func (p *passwords) showChange(w http.ResponseWriter, r *http.Request) {
	p.changePage(w, r, http.StatusOK, "")
}

func (p *passwords) changePage(w http.ResponseWriter, r *http.Request, status int, problem string) {
	u, ok := p.person(w, r)
	if !ok {
		return
	}
	var first []Input
	if u.Password != "" {
		first = []Input{{Name: "current", Label: "Present password", Type: "password", Autocomplete: "current-password"}}
	}
	WritePage(w, status, Page{Title: "Change your password", Lead: "Your other sessions end, and so do the logins of the command line.",
		Form: choose("/auth/password", "Save", problem, u.ID, nil, first...), Links: []Link{{Text: "Back to Bento", URL: "/"}}})
}

// person is who has a session in this browser. Without one it starts the sign-in.
func (p *passwords) person(w http.ResponseWriter, r *http.Request) (core.User, bool) {
	tok, ok, err := p.session(r)
	if err != nil {
		p.fail(w, r, err)
		return core.User{}, false
	}
	if !ok {
		p.begin(w, r, p.URL(r, p.Control, "/auth/password"))
		return core.User{}, false
	}
	u, err := p.people.User(r.Context(), tok.Identity.ID)
	if err != nil {
		p.fail(w, r, err)
		return core.User{}, false
	}
	return u, true
}

func (p *passwords) change(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	u, ok := p.person(w, r)
	if !ok {
		return
	}
	if problem := badPassword(r); problem != "" {
		p.changePage(w, r, http.StatusBadRequest, problem)
		return
	}
	if u.Password != "" {
		if !p.try(u.ID, "own") {
			p.changePage(w, r, http.StatusTooManyRequests, "Too many attempts. Wait a minute and try again.")
			return
		}
		_, right, err := p.verify(r.Context(), u.ID, r.PostFormValue("current"))
		if err != nil {
			p.fail(w, r, err)
			return
		}
		if !right {
			p.changePage(w, r, http.StatusUnauthorized, "The present password is not right.")
			return
		}
	}
	p.save(w, r, core.Identity{Kind: core.IdentityUser, ID: u.ID, Name: u.Name}, "/")
}

// save stores the password, ends every session that began before, and opens one.
func (p *passwords) save(w http.ResponseWriter, r *http.Request, id core.Identity, next string) {
	done, err := p.slot(r.Context())
	if err != nil {
		p.fail(w, r, err)
		return
	}
	hash, err := hashPassword(p.rand, r.PostFormValue("password"))
	done()
	if err == nil {
		_, err = p.people.UpdateUser(r.Context(), id.ID, func(u *core.User, exists bool) error {
			if !exists {
				return core.Errorf(core.ReasonForbidden, "an admin of Bento has removed %s", id.ID)
			}
			u.Password = hash
			return nil
		})
	}
	if err == nil {
		err = p.Tokens.deleteWhere(r.Context(), func(t core.Token) bool { return SignsIn(t, id) })
	}
	if err != nil {
		p.fail(w, r, err)
		return
	}
	p.openSession(w, r, id, passwordSessionTTL, next)
}

// SignsIn: the token lets this person in by itself, or leads to one that does.
func SignsIn(t core.Token, id core.Identity) bool {
	switch t.Purpose {
	case PurposeSession, PurposeLogin, purposeEnvSession, purposeEnvCode, purposeLoginCode, PurposeInvite:
		return t.Identity.Same(id)
	}
	return false
}

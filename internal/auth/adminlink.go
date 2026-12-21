package auth

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"bento/internal/config"
	"bento/internal/core"
)

const adminLinkTTL = 24 * time.Hour

// adminLink is the sign-in of a new installation: one admin, through a link that
// works once. A command on the server writes the hash of the link's token into the
// data directory, because only someone with access to that directory may create one.
type adminLink struct{ *Service }

type adminLinkFile struct {
	Hash      string    `json:"hash"`
	ExpiresAt time.Time `json:"expires_at"`
}

func adminLinkPath(cfg *config.Config) string { return filepath.Join(cfg.DataDir, "admin-link.json") }

// CreateAdminLink replaces any earlier link and returns the new one. It works
// while the control service runs, stops or has never started.
func CreateAdminLink(cfg *config.Config, rand io.Reader) (string, error) {
	secret, err := NewSecret(rand)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(adminLinkFile{Hash: HashToken(secret), ExpiresAt: time.Now().Add(adminLinkTTL)})
	if err != nil {
		return "", err
	}
	if err := leaveForService(adminLinkPath(cfg), raw); err != nil {
		return "", core.Wrap(core.ReasonInternal, err, "write the admin link to %s", cfg.DataDir)
	}
	return PublicURL(cfg) + "/auth/admin?token=" + secret, nil
}

// leaveForService writes a file into the data directory for the control service.
// The caller is root and the directory belongs to the service's user, who could
// have put a link where the file goes. A new file under a random name that is
// then renamed never follows one. The content is only a hash of 256 random bits,
// so everyone may read it.
func leaveForService(path string, content []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(content)
	if err = errors.Join(err, tmp.Chmod(0o644), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func (a *adminLink) begin(w http.ResponseWriter, _ *http.Request, _ string) {
	WritePage(w, http.StatusUnauthorized, Page{
		Title: "Sign in to Bento",
		Lead:  "Open the one-time link that bento install printed.",
		Text:  "The link works once. Run bento admin-link on the server to get a new one.",
	})
}

func (a *adminLink) register(mux *http.ServeMux) {
	// Opening the link only shows a button, so a chat client that previews links does not use it up.
	mux.HandleFunc("GET /auth/admin", func(w http.ResponseWriter, r *http.Request) {
		WritePage(w, http.StatusOK, Page{
			Title: "Sign in as admin", Lead: "This link signs in one browser and then stops working.",
			Form: &Form{Action: "/auth/admin", Button: "Sign in", Fields: map[string]string{"token": r.URL.Query().Get("token")}},
		})
	})
	mux.HandleFunc("POST /auth/admin", a.redeem)
}

func (a *adminLink) redeem(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	ok, err := a.consume(r.PostFormValue("token"))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	if !ok {
		WritePage(w, http.StatusUnauthorized, Page{Title: "This link does not work any more", Lead: "It was used already, or it is older than a day.", Text: "Run bento admin-link on the server to get a new one."})
		return
	}
	id := core.Identity{Kind: core.IdentityUser, ID: "admin", Name: "Admin", Admin: true}
	if len(a.cfg.Auth.Admins) > 0 {
		id = a.user(a.cfg.Auth.Admins[0], "", nil)
	}
	a.openSession(w, r, id, adminSessionTTL, "/")
}

func (a *adminLink) consume(token string) (bool, error) {
	a.Tokens.mu.Lock()
	defer a.Tokens.mu.Unlock()
	path := adminLinkPath(a.cfg)
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, core.Wrap(core.ReasonInternal, err, "read the admin link")
	}
	var f adminLinkFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return false, core.Wrap(core.ReasonInternal, err, "read the admin link")
	}
	if subtle.ConstantTimeCompare([]byte(f.Hash), []byte(HashToken(token))) != 1 || !time.Now().Before(f.ExpiresAt) {
		return false, nil
	}
	if err := os.Remove(path); err != nil {
		return false, core.Wrap(core.ReasonInternal, err, "use up the admin link")
	}
	return true, nil
}

// PublicURL is the address of the control hostname as other machines use it.
func PublicURL(cfg *config.Config) string {
	s := SitesOf(cfg)
	host := s.Control
	_, port, err := net.SplitHostPort(cfg.Listen)
	if err == nil && port != "" && port != map[string]string{"https": "443", "http": "80"}[s.Scheme] {
		host = net.JoinHostPort(host, port)
	}
	return s.Scheme + "://" + host
}

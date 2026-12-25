package auth

import (
	"cmp"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"bento/internal/atomicfile"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/urls"
)

const adminLinkTTL = 24 * time.Hour

// adminLinkFile holds the hash of an admin link's token. A command on the server
// writes it into the data directory, because only someone with access to that
// directory may create one.
type adminLinkFile struct {
	Hash      string    `json:"hash"`
	ExpiresAt time.Time `json:"expires_at"`
}

func adminLinkPath(cfg *config.Config) string { return filepath.Join(cfg.DataDir, "admin-link.json") }

// CreateAdminLink replaces any earlier link and returns the new one. It works
// while the control service runs, stops or has never started.
func CreateAdminLink(cfg *config.Config) (string, error) {
	secret, err := NewSecret(rand.Reader)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(adminLinkFile{Hash: core.HashToken(secret), ExpiresAt: time.Now().Add(adminLinkTTL)})
	if err != nil {
		return "", err
	}
	if err := leaveForService(adminLinkPath(cfg), raw); err != nil {
		return "", core.Wrap(core.ReasonInternal, err, "write the admin link to %s", cfg.DataDir)
	}
	return urls.Control(cfg) + "/auth/admin?token=" + secret, nil
}

// leaveForService writes a file into the data directory for the control service.
// The caller is root and the directory belongs to the service's user, who could
// have put a link where the file goes; it is not followed. The content is only a
// hash of 256 random bits, so everyone may read it.
func leaveForService(path string, content []byte) error {
	return atomicfile.Write(path, content, 0o644)
}

// adminLinkRoutes is the sign-in of a new installation. It works beside every
// method, so nobody is locked out when that one is broken.
func (s *Service) adminLinkRoutes(mux *http.ServeMux) {
	// Opening the link only shows a button, so a chat client that previews links does not use it up.
	mux.HandleFunc("GET /auth/admin", func(w http.ResponseWriter, r *http.Request) {
		WritePage(w, http.StatusOK, Page{
			Title: "Sign in as admin", Lead: "This link signs in one browser and then stops working.",
			Form: &Form{Action: "/auth/admin", Button: "Sign in", Fields: map[string]string{"token": r.URL.Query().Get("token")}},
		})
	})
	mux.HandleFunc("POST /auth/admin", s.redeemAdminLink)
}

func (s *Service) redeemAdminLink(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	ok, err := s.consumeAdminLink(r.PostFormValue("token"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !ok {
		WritePage(w, http.StatusUnauthorized, Page{Title: "This link does not work any more", Lead: "It was used already, or it is older than a day.", Text: "Run bento admin-link on the server to get a new one."})
		return
	}
	id := core.Identity{Kind: core.IdentityUser, ID: "admin", Name: "Admin", Admin: true}
	if len(s.cfg.Auth.Admins) > 0 {
		id = s.user(s.cfg.Auth.Admins[0], "", nil)
	}
	// Whoever can write to the data directory rules the installation, so the link
	// also undoes a block or a lost role.
	_, err = s.people.UpdateUser(r.Context(), id.ID, func(u *core.User, exists bool) error {
		if !exists {
			*u = core.User{CreatedAt: time.Now(), CreatedBy: "admin-link"}
		}
		u.Name, u.Role, u.Blocked = cmp.Or(u.Name, id.Name), core.RoleAdmin, false
		return nil
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.openSession(w, r, id, adminSessionTTL, "/")
}

func (s *Service) consumeAdminLink(token string) (bool, error) {
	s.Tokens.mu.Lock()
	defer s.Tokens.mu.Unlock()
	path := adminLinkPath(s.cfg)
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
	if subtle.ConstantTimeCompare([]byte(f.Hash), []byte(core.HashToken(token))) != 1 || !time.Now().Before(f.ExpiresAt) {
		return false, nil
	}
	if err := os.Remove(path); err != nil {
		return false, core.Wrap(core.ReasonInternal, err, "use up the admin link")
	}
	return true, nil
}

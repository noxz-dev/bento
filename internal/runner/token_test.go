package runner

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"bento/internal/protocol"
)

func TestRenewIfDue(t *testing.T) {
	file := filepath.Join(t.TempDir(), "token")
	var calls []string
	refuse, refuseStored := false, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in protocol.RenewRequest
		json.NewDecoder(r.Body).Decode(&in)
		now, _ := os.ReadFile(file)
		calls = append(calls, r.Header.Get("Authorization"))
		if in.Stored && string(now) != "fresh\n" {
			t.Errorf("reported as stored too early: %q", now)
		}
		if refuse || refuseStored && in.Stored {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		out := protocol.RenewResponse{Token: "fresh"}
		if in.Stored {
			out.Token = ""
		}
		json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	now := time.Now()
	run := func(age time.Duration, fails bool, token string, want int) {
		t.Helper()
		calls = nil
		if err := os.WriteFile(file, []byte("present\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(file, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
		if err := renewIfDue(t.Context(), srv.Client(), srv.URL, file, now); (err != nil) != fails {
			t.Errorf("%s: %v", age, err)
		}
		if raw, _ := os.ReadFile(file); string(raw) != token+"\n" || len(calls) != want {
			t.Errorf("%s: the file holds %q after %q", age, raw, calls)
		}
	}
	run(time.Hour, false, "present", 0)
	run(25*time.Hour, false, "fresh", 2)
	if calls[0] != "Bearer present" || calls[1] != "Bearer fresh" {
		t.Errorf("%q", calls)
	}
	run(-time.Hour, false, "fresh", 2)
	refuseStored = true // the token is renewed all the same
	run(25*time.Hour, false, "fresh", 2)
	refuse = true
	run(25*time.Hour, true, "present", 1)
}

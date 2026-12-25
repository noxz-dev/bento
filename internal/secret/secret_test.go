package secret_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"bento/internal/core"
	"bento/internal/secret"
	"bento/internal/store"
)

func seeded(seed byte) io.Reader { return rand.NewChaCha8([32]byte{seed}) }

func openStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "bento.db"))
	must(t, err)
	t.Cleanup(func() { s.Close() })
	return s
}

func newSource(s core.Store) *secret.Source {
	return secret.New(s, bytes.Repeat([]byte{7}, 32), seeded(1))
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantReason(t *testing.T, err error, r core.Reason) {
	t.Helper()
	if !core.IsReason(err, r) {
		t.Fatalf("got error %v, want reason %s", err, r)
	}
}

func TestLoadKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "etc", "secret.key")
	if _, err := secret.LoadKeys(path, false); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing key without create: %v", err)
	}
	const n = 8 // concurrent first starts agree on one key
	keys := make([][]byte, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			got, err := secret.LoadKeys(path, true)
			if err != nil || len(got) != 1 {
				t.Error(len(got), err)
				return
			}
			keys[i] = got[0]
		})
	}
	wg.Wait()
	again, err := secret.LoadKeys(path, false)
	must(t, err)
	for _, k := range keys {
		if len(k) != 32 || !bytes.Equal(k, again[0]) {
			t.Fatalf("keys differ: %x and %x", k, again)
		}
	}
	info, err := os.Stat(path)
	must(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Errorf("key file mode is %v", info.Mode())
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Errorf("temporary files left: %v", entries)
	}
	for _, mode := range []fs.FileMode{0o640, 0o604, 0o620} {
		must(t, os.Chmod(path, mode))
		if _, err := secret.LoadKeys(path, true); err == nil {
			t.Errorf("a key file with mode %o was accepted", mode)
		}
	}
}

func TestLoadKeyRefusesDamagedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret.key")
	for _, content := range []string{"", "not base64!", "c2hvcnQ=", strings.Repeat("A", 43) + "=\nc2hvcnQ="} {
		must(t, os.WriteFile(path, []byte(content), 0o600))
		if _, err := secret.LoadKeys(path, true); err == nil {
			t.Errorf("key file with content %q was accepted", content)
		}
		if b, _ := os.ReadFile(path); string(b) != content {
			t.Errorf("the damaged key file was replaced")
		}
	}
}

func TestGenerated(t *testing.T) {
	st, ctx := openStore(t), t.Context()
	src := newSource(st)
	a, err := src.Generated(ctx, "aaaaaa", "db")
	must(t, err)
	if !regexp.MustCompile(`^[A-Za-z0-9_-]{32,}$`).MatchString(a) {
		t.Errorf("generated value %q", a)
	}
	b, err := src.Generated(ctx, "bbbbbb", "db")
	must(t, err)
	other, err := src.Generated(ctx, "aaaaaa", "admin")
	must(t, err)
	if a == b || a == other {
		t.Error("two credentials share a value")
	}

	restarted := secret.New(st, bytes.Repeat([]byte{7}, 32), seeded(2))
	if again, err := restarted.Generated(ctx, "aaaaaa", "db"); err != nil || again != a {
		t.Errorf("after a restart: %q, %v, want the same value", again, err)
	}

	must(t, src.RotateGenerated(ctx, "aaaaaa"))
	rotated, err := src.Generated(ctx, "aaaaaa", "db")
	must(t, err)
	if rotated == a {
		t.Error("rotation kept the value")
	}
	if kept, err := src.Generated(ctx, "bbbbbb", "db"); err != nil || kept != b {
		t.Errorf("rotating one environment changed another: %q, %v", kept, err)
	}
}

func TestGeneratedFollowsTheRandomSource(t *testing.T) {
	var got [2]string
	for i := range got {
		v, err := newSource(openStore(t)).Generated(t.Context(), "aaaaaa", "db")
		must(t, err)
		got[i] = v
	}
	if got[0] != got[1] {
		t.Error("the same seed gave two values")
	}
	src := secret.New(openStore(t), make([]byte, 32), strings.NewReader("short"))
	if v, err := src.Generated(t.Context(), "aaaaaa", "db"); err == nil {
		t.Errorf("an exhausted random source gave %q", v)
	}
}

func TestGeneratedIsCreatedOnce(t *testing.T) {
	src := newSource(openStore(t))
	const n = 32
	values := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			var err error
			if values[i], err = src.Generated(t.Context(), "aaaaaa", "db"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if distinct := slices.Compact(slices.Sorted(slices.Values(values))); len(distinct) != 1 {
		t.Errorf("%d different values from concurrent calls", len(distinct))
	}
}

func TestNamed(t *testing.T) {
	src, ctx := newSource(openStore(t)), t.Context()
	_, err := src.Named(ctx, "STRIPE_KEY", "api")
	wantReason(t, err, core.ReasonSecretMissing)

	must(t, src.SetNamed(ctx, "STRIPE_KEY", "sk_test_12345", []string{"worker", "api", "api"}, "user:anna"))
	if v, err := src.Named(ctx, "STRIPE_KEY", "api"); err != nil || v != "sk_test_12345" {
		t.Errorf("granted component got %q, %v", v, err)
	}
	_, err = src.Named(ctx, "STRIPE_KEY", "web")
	wantReason(t, err, core.ReasonSecretMissing)
	if strings.Contains(err.Error(), "sk_test") {
		t.Errorf("the error shows the value: %v", err)
	}

	infos, err := src.ListNamed(ctx)
	must(t, err)
	if len(infos) != 1 || infos[0].Name != "STRIPE_KEY" || !slices.Equal(infos[0].Grants, []string{"api", "worker"}) ||
		infos[0].UpdatedBy != "user:anna" || infos[0].UpdatedAt.IsZero() {
		t.Errorf("list: %+v", infos)
	}

	must(t, src.SetNamed(ctx, "STRIPE_KEY", "sk_test_12345", []string{"web"}, "user:anna"))
	_, err = src.Named(ctx, "STRIPE_KEY", "api")
	wantReason(t, err, core.ReasonSecretMissing)

	wantReason(t, src.DeleteNamed(ctx, ""), core.ReasonInvalidRequest)
	must(t, src.DeleteNamed(ctx, "STRIPE_KEY"))
	_, err = src.Named(ctx, "STRIPE_KEY", "web")
	wantReason(t, err, core.ReasonSecretMissing)
}

// slowStore deletes a secret while somebody holds what they read of it.
type slowStore struct {
	core.Store
	meanwhile func()
}

func (s *slowStore) GetSecret(ctx context.Context, scope, name string) ([]byte, []byte, error) {
	sealed, meta, err := s.Store.GetSecret(ctx, scope, name)
	if s.meanwhile != nil {
		go s.meanwhile()
		synctest.Wait()
	}
	return sealed, meta, err
}

func TestADeletedSecretStaysDeleted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, ctx := &slowStore{Store: openStore(t)}, t.Context()
		src := newSource(st)
		must(t, src.SetNamed(ctx, "KEY", "value-one", nil, "a"))
		st.meanwhile = func() {
			if err := src.DeleteNamed(ctx, "KEY"); err != nil {
				t.Error(err)
			}
		}
		must(t, src.GrantNamed(ctx, "KEY", []string{"api"}, "b"))
		synctest.Wait()
		if left, err := src.ListNamed(ctx); err != nil || len(left) != 0 {
			t.Errorf("a change of the grants brought it back: %+v, %v", left, err)
		}
	})
}

func TestNamedVersion(t *testing.T) {
	src, ctx := newSource(openStore(t)), t.Context()
	version := func() string {
		t.Helper()
		v, err := src.NamedVersion(ctx, "KEY")
		must(t, err)
		return v
	}
	if v := version(); v != "" {
		t.Errorf("version of an absent secret: %q", v)
	}
	must(t, src.SetNamed(ctx, "KEY", "value-one", nil, "a"))
	one := version()
	must(t, src.SetNamed(ctx, "KEY", "value-one", []string{"api"}, "b"))
	if one == "" || version() != one {
		t.Error("the version changed although the value did not")
	}
	must(t, src.SetNamed(ctx, "KEY", "value-two", nil, "a"))
	if version() == one {
		t.Error("the version did not change with the value")
	}
}

func TestSetNamedRefuses(t *testing.T) {
	src, ctx := newSource(openStore(t)), t.Context()
	wantReason(t, src.SetNamed(ctx, "KEY", "seven77", nil, "a"), core.ReasonInvalidRequest)
	wantReason(t, src.SetNamed(ctx, "KEY", "üüüü", nil, "a"), core.ReasonInvalidRequest) // 8 bytes, 4 characters
	for _, name := range []string{"", "a b", "../x", "1X", "K\x00"} {
		wantReason(t, src.SetNamed(ctx, name, "long enough", nil, "a"), core.ReasonInvalidRequest)
	}
	must(t, src.SetNamed(ctx, "KEY", "eight888", nil, "a"))
}

func TestStoredFormIsBoundToKeyScopeAndName(t *testing.T) {
	st, ctx := openStore(t), t.Context()
	src := newSource(st)
	value, err := src.Generated(ctx, "aaaaaa", "db")
	must(t, err)
	must(t, src.SetNamed(ctx, "KEY", "named-value", []string{"api"}, "a"))

	backup := filepath.Join(t.TempDir(), "copy.db")
	must(t, st.Backup(ctx, backup))
	raw, err := os.ReadFile(backup)
	must(t, err)
	if bytes.Contains(raw, []byte(value)) || bytes.Contains(raw, []byte("named-value")) {
		t.Error("the snapshot holds a readable secret")
	}

	if v, err := secret.New(st, bytes.Repeat([]byte{8}, 32), seeded(1)).Generated(ctx, "aaaaaa", "db"); err == nil {
		t.Errorf("another key gave %q", v)
	}

	// The generated secret of one environment, copied over that of another.
	const scope = "env/aaaaaa"
	sealed, meta, err := st.GetSecret(ctx, scope, "db")
	must(t, err)
	for _, target := range []struct {
		env  core.EnvID
		name string
	}{{"bbbbbb", "db"}, {"aaaaaa", "admin"}} {
		must(t, st.PutSecret(ctx, "env/"+string(target.env), target.name, sealed, meta))
		if v, err := src.Generated(ctx, target.env, target.name); err == nil {
			t.Errorf("a ciphertext moved to %v decrypts to %q", target, v)
		}
	}
	sealed[len(sealed)-1] ^= 1
	must(t, st.PutSecret(ctx, scope, "db", sealed, meta))
	if v, err := src.Generated(ctx, "aaaaaa", "db"); err == nil {
		t.Errorf("a changed ciphertext decrypts to %q", v)
	}
}

func TestReseal(t *testing.T) {
	ctx := t.Context()
	st := openStore(t)
	before, after := bytes.Repeat([]byte{7}, 32), bytes.Repeat([]byte{9}, 32)
	src := secret.New(st, before, seeded(1))
	must(t, src.SetNamed(ctx, "license", "a long licence", []string{"api"}, "ada"))
	made, err := src.Generated(ctx, "aaaaaa", "db")
	must(t, err)
	version, err := src.NamedVersion(ctx, "license")
	must(t, err)

	read := func(what string, src *secret.Source, ok bool) {
		t.Helper()
		v, err := src.Named(ctx, "license", "api")
		g, gerr := src.Generated(ctx, "aaaaaa", "db")
		if got := err == nil && gerr == nil && v == "a long licence" && g == made; got != ok {
			t.Errorf("%s: %q, %v, %v", what, v, err, gerr)
		}
	}
	read("both keys, before", secret.New(st, after, seeded(2), before), true) // a crash before the database changed
	if n, err := secret.Reseal(ctx, st, [][]byte{after, before}, seeded(3)); n != 2 || err != nil {
		t.Fatal(n, err)
	}
	read("the new key", secret.New(st, after, seeded(2)), true)
	read("the old key", secret.New(st, before, seeded(2)), false)
	read("both keys, after", secret.New(st, after, seeded(2), before), true)
	if v, err := secret.New(st, after, seeded(2)).NamedVersion(ctx, "license"); v != version || err != nil {
		t.Errorf("components would be deployed again: %s, %v", v, err)
	}
	if err := secret.Fits(ctx, st, [][]byte{after}); err != nil {
		t.Error(err)
	}
	if secret.Fits(ctx, st, [][]byte{before}) == nil {
		t.Error("the old key fits")
	}

	// One value that nobody can read stops everything.
	must(t, st.PutSecret(ctx, "named", "zz", []byte("damaged"), nil))
	if _, err := secret.Reseal(ctx, st, [][]byte{before, after}, seeded(4)); err == nil {
		t.Error("a damaged value was passed over")
	}
	read("after the failure", secret.New(st, after, seeded(2)), true)
}

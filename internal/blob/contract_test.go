package blob_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"bento/internal/blob"
	"bento/internal/config"
	"bento/internal/core"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func put(t testing.TB, b core.BlobStore, key, content string) {
	t.Helper()
	must(t, b.Put(t.Context(), key, strings.NewReader(content), int64(len(content))))
}

func get(t testing.TB, b core.BlobStore, key string) string {
	t.Helper()
	r, err := b.Get(t.Context(), key)
	must(t, err)
	defer r.Close()
	content, err := io.ReadAll(r)
	must(t, err)
	return string(content)
}

func keys(t testing.TB, b core.BlobStore, prefix string) []string {
	t.Helper()
	infos, err := b.List(t.Context(), prefix)
	must(t, err)
	out := []string{}
	for _, i := range infos {
		out = append(out, i.Key)
	}
	return out
}

func TestDir(t *testing.T) {
	contract(t, func(t *testing.T) core.BlobStore { return blob.NewDir(filepath.Join(t.TempDir(), "blobs")) })
}

func TestS3(t *testing.T) {
	cfg := startMinio(t)
	n := 0
	contract(t, func(t *testing.T) core.BlobStore {
		n++
		cfg := cfg
		cfg.Prefix = fmt.Sprintf("/install-%d/", n)
		b, err := blob.NewS3(cfg)
		must(t, err)
		return b
	})

	t.Run("prefixes separate installations", func(t *testing.T) {
		one, two := cfg, cfg
		one.Prefix, two.Prefix = "bento", "bento2"
		a, err := blob.NewS3(one)
		must(t, err)
		b, err := blob.NewS3(two)
		must(t, err)
		put(t, b, "state/x", "x")
		if got := keys(t, a, ""); len(got) != 0 {
			t.Errorf("one installation lists the blobs of another: %v", got)
		}
	})

	// "The bucket says none" and "the bucket cannot be read" decide whether a
	// fresh server may start empty.
	t.Run("a bucket that cannot be read is an error", func(t *testing.T) {
		missing, denied := cfg, cfg
		missing.Bucket = "no-such-bucket"
		denied.AccessKey = "someone-else"
		stopped := cfg
		stopped.Endpoint = "127.0.0.1:1"
		for name, c := range map[string]config.Blob{"missing bucket": missing, "wrong credentials": denied, "nothing listens": stopped} {
			b, err := blob.NewS3(c)
			must(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if _, err := b.List(ctx, "state/"); err == nil {
				t.Errorf("%s: List succeeded", name)
			}
			if _, err := b.Get(ctx, "state/x"); err == nil || errors.Is(err, core.ErrBlobNotFound) {
				t.Errorf("%s: Get returned %v, want an error other than not found", name, err)
			}
			db := filepath.Join(t.TempDir(), "bento.db")
			if restored, _, err := blob.Restore(ctx, b, db, keep); err == nil || restored {
				t.Errorf("%s: Restore returned %v, %v", name, restored, err)
			}
			if _, err := os.Stat(db); err == nil {
				t.Errorf("%s: Restore created a database", name)
			}
		}
	})

	t.Run("snapshot and restore", func(t *testing.T) {
		cfg := cfg
		cfg.Prefix = "snapshots"
		b, err := blob.NewS3(cfg)
		must(t, err)
		snapshotAndRestore(t, b)
	})
}

// contract holds for every implementation of core.BlobStore.
func contract(t *testing.T, newStore func(*testing.T) core.BlobStore) {
	t.Run("put, get, replace, delete", func(t *testing.T) {
		b, ctx := newStore(t), t.Context()
		if _, err := b.Get(ctx, "jobs/env/run/report.xml"); !errors.Is(err, core.ErrBlobNotFound) {
			t.Fatalf("get of a missing blob: %v", err)
		}
		put(t, b, "jobs/env/run/report.xml", "one")
		put(t, b, "jobs/env/run/report.xml", "second")
		if got := get(t, b, "jobs/env/run/report.xml"); got != "second" {
			t.Errorf("got %q", got)
		}
		if _, err := b.Get(ctx, "jobs/env"); !errors.Is(err, core.ErrBlobNotFound) {
			t.Errorf("get of a folder: %v", err)
		}
		must(t, b.Delete(ctx, "jobs/env/run/report.xml"))
		must(t, b.Delete(ctx, "jobs/env/run/report.xml"))
		if _, err := b.Get(ctx, "jobs/env/run/report.xml"); !errors.Is(err, core.ErrBlobNotFound) {
			t.Errorf("get after delete: %v", err)
		}
		put(t, b, "empty", "")
		if got := get(t, b, "empty"); got != "" {
			t.Errorf("empty blob holds %q", got)
		}
	})

	t.Run("list", func(t *testing.T) {
		b := newStore(t)
		if got := keys(t, b, "logs/"); len(got) != 0 {
			t.Errorf("a new store lists %v", got)
		}
		for _, k := range []string{"logs/ab/2", "logs/ab/10", "logs/a/1", "state/x", "logs-old"} {
			put(t, b, k, "12345")
		}
		for prefix, want := range map[string][]string{
			"":         {"logs-old", "logs/a/1", "logs/ab/10", "logs/ab/2", "state/x"},
			"logs/":    {"logs/a/1", "logs/ab/10", "logs/ab/2"},
			"logs/a":   {"logs/a/1", "logs/ab/10", "logs/ab/2"},
			"logs/ab/": {"logs/ab/10", "logs/ab/2"},
			"nothing/": {},
		} {
			if got := keys(t, b, prefix); !slices.Equal(got, want) {
				t.Errorf("prefix %q: got %v, want %v", prefix, got, want)
			}
		}
		infos, err := b.List(t.Context(), "state/")
		must(t, err)
		if infos[0].Size != 5 || time.Since(infos[0].ModTime).Abs() > time.Hour {
			t.Errorf("info %+v", infos[0])
		}
	})

	t.Run("size must match", func(t *testing.T) {
		b, ctx := newStore(t), t.Context()
		put(t, b, "k", "before")
		for _, size := range []int64{3, 100} {
			if err := b.Put(ctx, "k", strings.NewReader("content"), size); err == nil {
				t.Errorf("7 bytes were accepted as %d", size)
			}
			if err := b.Put(ctx, "k", io.MultiReader(strings.NewReader("content")), size); err == nil {
				t.Errorf("a stream of 7 bytes was accepted as %d", size)
			}
		}
		if got := get(t, b, "k"); got != "before" {
			t.Errorf("a refused put left %q", got)
		}
		must(t, b.Put(ctx, "k", io.MultiReader(strings.NewReader("streamed")), -1))
		if got := get(t, b, "k"); got != "streamed" {
			t.Errorf("unknown size: got %q", got)
		}
		r := strings.NewReader("skip-rest")
		r.Seek(5, io.SeekStart)
		must(t, b.Put(ctx, "k", r, 4))
		if got := get(t, b, "k"); got != "rest" {
			t.Errorf("reader that was already advanced: got %q", got)
		}
	})

	t.Run("a put that fails keeps the old blob", func(t *testing.T) {
		b := newStore(t)
		put(t, b, "k", "before")
		boom := errors.New("boom")
		broken := io.MultiReader(strings.NewReader("half"), &failingReader{boom})
		if err := b.Put(t.Context(), "k", broken, 100); !errors.Is(err, boom) {
			t.Errorf("got %v, want the error of the reader", err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := b.Put(ctx, "k", strings.NewReader("late"), 4); !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled put: %v", err)
		}
		if got := get(t, b, "k"); got != "before" {
			t.Errorf("got %q", got)
		}
		if got := keys(t, b, ""); !slices.Equal(got, []string{"k"}) {
			t.Errorf("a failed put is listed: %v", got)
		}
	})

	t.Run("keys that are refused", func(t *testing.T) {
		b, ctx := newStore(t), t.Context()
		for _, k := range []string{"", ".", "..", "../x", "a/../../x", "a/../b", "/etc/passwd", "a//b", "a/", "./a", `a\..\b`, "a\x00b", ".tmp/x"} {
			if err := b.Put(ctx, k, strings.NewReader("x"), 1); err == nil {
				t.Errorf("put %q succeeded", k)
			}
			if _, err := b.Get(ctx, k); err == nil || errors.Is(err, core.ErrBlobNotFound) {
				t.Errorf("get %q: %v", k, err)
			}
			if err := b.Delete(ctx, k); err == nil {
				t.Errorf("delete %q succeeded", k)
			}
		}
		if got := keys(t, b, ""); len(got) != 0 {
			t.Errorf("stored %v", got)
		}
	})

	t.Run("concurrent writers and readers see whole blobs", func(t *testing.T) {
		b, ctx := newStore(t), t.Context()
		const size = 100_000
		content := func(i int) string { return strings.Repeat(string(rune('a'+i)), size) }
		put(t, b, "shared/k", content(0))
		var wg sync.WaitGroup
		for i := range 4 {
			wg.Go(func() {
				own := fmt.Sprintf("own/%d/k", i)
				for range 10 {
					if err := errors.Join(
						b.Put(ctx, "shared/k", strings.NewReader(content(i)), size),
						b.Put(ctx, own, strings.NewReader("x"), 1),
						b.Delete(ctx, own), // removes a folder that others are creating next to
					); err != nil {
						t.Error(err)
					}
				}
			})
			wg.Go(func() {
				for range 10 {
					r, err := b.Get(ctx, "shared/k")
					if err != nil {
						t.Error(err)
						return
					}
					got, err := io.ReadAll(r)
					r.Close()
					if err != nil || len(got) != size || strings.Trim(string(got), string(got[:1])) != "" {
						t.Errorf("read a mix of two writes: %d bytes, %v", len(got), err)
					}
				}
			})
		}
		wg.Wait()
	})
}

type failingReader struct{ err error }

func (f *failingReader) Read([]byte) (int, error) { return 0, f.err }

func TestDirStaysInside(t *testing.T) {
	outside := t.TempDir()
	must(t, os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0o600))
	dir := t.TempDir()
	must(t, os.Symlink(outside, filepath.Join(dir, "link")))
	b, ctx := blob.NewDir(dir), t.Context()
	if _, err := b.Get(ctx, "link/secret"); err == nil {
		t.Error("read through a symbolic link")
	}
	if err := b.Put(ctx, "link/new", strings.NewReader("x"), 1); err == nil {
		t.Error("wrote through a symbolic link")
	}
	if err := b.Delete(ctx, "link/secret"); err == nil {
		t.Error("deleted through a symbolic link")
	}
	if got := keys(t, b, ""); len(got) != 0 {
		t.Errorf("listed %v", got)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 1 {
		t.Errorf("the outside folder holds %v", entries)
	}
}

func TestDirIgnoresUnfinishedPut(t *testing.T) {
	dir := t.TempDir()
	tmp := filepath.Join(dir, ".tmp")
	must(t, os.Mkdir(tmp, 0o700))
	old := filepath.Join(tmp, "OLD")
	must(t, os.WriteFile(old, []byte("half"), 0o600))
	must(t, os.WriteFile(filepath.Join(tmp, "NEW"), []byte("in progress"), 0o600))
	must(t, os.Chtimes(old, time.Time{}, time.Now().Add(-48*time.Hour)))
	b := blob.NewDir(dir)
	put(t, b, "k", "v")
	if got := keys(t, b, ""); !slices.Equal(got, []string{"k"}) {
		t.Errorf("listed %v", got)
	}
	if entries, _ := os.ReadDir(tmp); len(entries) != 1 || entries[0].Name() != "NEW" {
		t.Errorf("temporary files left: %v", entries)
	}
}

func TestNewS3Config(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "key")
	must(t, os.WriteFile(keyFile, []byte("sekrit\n"), 0o600))
	good := config.Blob{Endpoint: "https://s3.example.com/", Bucket: "bento", AccessKey: "a", SecretKeyFile: keyFile}
	if _, err := blob.NewS3(good); err != nil {
		t.Errorf("valid config: %v", err)
	}
	for name, change := range map[string]func(*config.Blob){
		"no bucket":        func(c *config.Blob) { c.Bucket = "" },
		"no endpoint":      func(c *config.Blob) { c.Endpoint = "" },
		"plain HTTP":       func(c *config.Blob) { c.Endpoint = "http://s3.example.com" },
		"missing key file": func(c *config.Blob) { c.SecretKeyFile = keyFile + "x" },
		"no secret key":    func(c *config.Blob) { c.SecretKeyFile = "" },
		"no access key":    func(c *config.Blob) { c.AccessKey = "" },
		"bad prefix":       func(c *config.Blob) { c.Prefix = "../other" },
	} {
		c := good
		change(&c)
		if _, err := blob.NewS3(c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

const minioImage = "minio/minio:latest"

// startMinio runs a server for this test and creates the bucket "bento". The
// container ends on its own after two minutes, also when the test is killed.
func startMinio(t *testing.T) config.Blob {
	t.Helper()
	if testing.Short() {
		t.Skip("needs Docker")
	}
	if out, err := exec.Command("docker", "image", "inspect", minioImage).CombinedOutput(); err != nil {
		t.Skipf("needs Docker with the image %s: %v %s", minioImage, err, bytes.TrimSpace(out))
	}
	name := "bento-blob-test-" + strings.ToLower(rand.Text()[:8])
	cmd := exec.Command("docker", "run", "--rm", "--pull=never", "--name", name, "-p", "127.0.0.1::9000", "--tmpfs", "/data",
		"-e", "MINIO_ROOT_USER=bentotest", "-e", "MINIO_ROOT_PASSWORD=bentotest-secret",
		"--entrypoint", "timeout", minioImage, "120", "minio", "server", "/data")
	pipe, err := cmd.StdoutPipe()
	must(t, err)
	cmd.Stderr = cmd.Stdout
	must(t, cmd.Start())
	t.Cleanup(func() {
		exec.Command("docker", "rm", "-f", "-v", name).Run()
		cmd.Wait()
	})
	var log strings.Builder
	ready := false
	for lines := bufio.NewScanner(pipe); !ready && lines.Scan(); {
		fmt.Fprintln(&log, lines.Text())
		ready = strings.HasPrefix(lines.Text(), "API:")
	}
	if !ready {
		t.Fatalf("minio did not start:\n%s", log.String())
	}
	go io.Copy(io.Discard, pipe)
	out, err := exec.Command("docker", "port", name, "9000/tcp").Output()
	must(t, err)
	endpoint := strings.TrimSpace(string(out))

	t.Setenv("BENTO_TEST_S3_SECRET", "bentotest-secret")
	client, err := minio.New(endpoint, &minio.Options{Creds: credentials.NewStaticV4("bentotest", "bentotest-secret", "")})
	must(t, err)
	must(t, client.MakeBucket(t.Context(), "bento", minio.MakeBucketOptions{}))
	return config.Blob{Endpoint: endpoint, Bucket: "bento", AccessKey: "bentotest", SecretKeyEnv: "BENTO_TEST_S3_SECRET", Insecure: true}
}

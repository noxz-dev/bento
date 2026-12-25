package runner_test

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"bento/internal/core"
)

// keeper is a project with a service that uses a volume.
func (h *host) keeper(command string) *project {
	p := h.project("shop", "aaaaaa")
	p.volumes["db-data"] = m{}
	p.add(h.prefix, "db", m{
		"command": []string{"sh", "-c", command}, "user": "0:0", "cap_add": []string{"CHOWN", "FOWNER"},
		"volumes": []any{m{"type": "volume", "source": "db-data", "target": "/data"}},
	}, nil)
	return p
}

// look describes a volume as a container sees it.
func look(t *testing.T, volume string) string {
	t.Helper()
	return mustDocker(t, "run", "--rm", "--network", "none", "-v", volume+":/data:ro", "alpine:3", "sh", "-c",
		`cd /data && find . | sort | xargs stat -c '%n %F %a %u:%g %h %Y' && find . -type f | sort | xargs sha256sum && readlink link; true`)
}

func TestVolumesMoveBetweenHosts(t *testing.T) {
	a := newHost(t)
	b := &host{t: t, prefix: a.prefix + "x", archive: newArchive()}
	b.opts = a.opts
	b.opts.Prefix, b.opts.HostID, b.opts.DataDir = b.prefix, "h2", t.TempDir()
	b = b.launch()
	ctx := t.Context()

	from := a.keeper(`umask 077; mkdir -p /data/deep/er /data/empty; dd if=/dev/urandom of=/data/deep/er/big bs=1M count=20 2>/dev/null
echo hi > /data/plain; ln -s plain /data/link; ln /data/plain /data/hard; chown 70:71 /data/plain /data/deep; chmod 4750 /data/plain; chown 70:70 /data; chmod 700 /data
echo done; exec sleep 1000`)
	a.apply(from)
	volume := from.Name + "_db-data"
	container := from.Name + "-db-1"
	for !strings.Contains(mustDocker(t, "logs", container), "done") {
		time.Sleep(100 * time.Millisecond)
	}
	if err := a.runner().ReadVolume(ctx, from.Name, "db-data", io.Discard); !core.IsReason(err, core.ReasonConflict) {
		t.Errorf("a volume in use was read: %v", err)
	}
	if err := a.runner().ReadVolume(ctx, from.Name, "none", io.Discard); !core.IsReason(err, core.ReasonNotFound) {
		t.Errorf("a volume that does not exist: %v", err)
	}
	if err := a.runner().Stop(ctx, from.Name); err != nil {
		t.Fatal(err)
	}
	want := look(t, volume)

	to := b.keeper(`echo started; exec sleep 1000`)
	if err := b.runner().Prepare(ctx, to.request().Project); err != nil {
		t.Fatal(err)
	}
	states, err := b.runner().Projects(ctx)
	if err != nil || !slices.ContainsFunc(states, func(p core.ProjectState) bool { return p.Env == to.Env && len(p.Containers) == 0 }) {
		t.Errorf("a prepared project is not reported: %+v, %v", states, err)
	}
	r, w := io.Pipe()
	go func() { w.CloseWithError(a.runner().ReadVolume(ctx, from.Name, "db-data", w)) }()
	if err := b.runner().WriteVolume(ctx, to.Name, "db-data", r); err != nil {
		t.Fatal(err)
	}
	copied := to.Name + "_db-data"
	want = strings.ReplaceAll(want, " 4750 ", " 750 ") // no program in a volume runs as somebody else
	if got := look(t, copied); got != want {
		t.Errorf("the copy differs:\n%s\nwant\n%s", got, want)
	}

	// Compose has to take the volume as its own.
	b.apply(to)
	if got := look(t, copied); got != want {
		t.Errorf("the service started with something else:\n%s", got)
	}

	// Half an archive leaves no volume, and none of the containers that used it.
	var whole bytes.Buffer
	if err := a.runner().ReadVolume(ctx, from.Name, "db-data", &whole); err != nil {
		t.Fatal(err)
	}
	broke := errors.New("the source is gone")
	r, w = io.Pipe()
	go func() { w.Write(whole.Bytes()[:whole.Len()/2]); w.CloseWithError(broke) }()
	if err := b.runner().WriteVolume(ctx, to.Name, "db-data", r); !errors.Is(err, broke) {
		t.Errorf("half an archive: %v", err)
	}
	if out, err := docker("volume", "inspect", copied); err == nil {
		t.Errorf("half a volume is left: %s", out)
	}

	if err := b.runner().WriteVolume(ctx, to.Name, "db-data", bytes.NewReader(whole.Bytes())); err != nil {
		t.Fatal(err)
	}
	for range 2 { // it may be repeated
		if err := b.runner().RemoveVolume(ctx, to.Name, "db-data"); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.runner().Remove(ctx, to.Name); err != nil {
		t.Fatal(err)
	}
	if left := mustDocker(t, "ps", "-aq", "--filter", "label=bento.prefix="+b.prefix); left != "" {
		t.Errorf("containers are left: %s", left)
	}
}

func TestTwoRunnersOnOneDockerShareTheVolume(t *testing.T) {
	a := newHost(t)
	b := a.second("h2")
	p := a.keeper(`echo hi > /data/x; exec sleep 1000`)
	a.apply(p)
	if err := b.runner().WriteVolume(t.Context(), p.Name, "db-data", strings.NewReader("")); !core.IsReason(err, core.ReasonConflict) {
		t.Errorf("the volume was replaced by itself: %v", err)
	}
	if !strings.Contains(look(t, p.Name+"_db-data"), "./x") {
		t.Error("the data is gone")
	}
}

// The data of a real server has to be as good on the other host.
func TestAPostgresServerWorksWithACopiedVolume(t *testing.T) {
	a := newHost(t)
	b := &host{t: t, prefix: a.prefix + "x", archive: newArchive()}
	b.opts = a.opts
	b.opts.Prefix, b.opts.HostID, b.opts.DataDir = b.prefix, "h2", t.TempDir()
	b = b.launch()
	server := func(h *host, password string) (*project, func(string) string) {
		p := h.project("shop", "aaaaaa")
		p.volumes["postgres-data"] = m{}
		p.add(h.prefix, "postgres", m{
			"image": "postgres:17-alpine", "read_only": false, "tmpfs": []string{"/tmp:mode=1777", "/var/run/postgresql:mode=1777"},
			"cap_add": []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "KILL", "SETGID", "SETUID"}, "stop_grace_period": "30s",
			"volumes": []any{m{"type": "volume", "source": "postgres-data", "target": "/var/lib/postgresql/data"}},
		}, map[string]core.Value{"POSTGRES_PASSWORD": {V: password, Sensitive: true}})
		return p, func(query string) string {
			t.Helper()
			for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(200 * time.Millisecond) {
				// Over TCP, because the image starts a server without it while it sets itself up.
				out, err := docker("exec", "-e", "PGPASSWORD=of-the-first", p.Name+"-postgres-1", "psql", "-h", "127.0.0.1", "-U", "postgres", "-Atc", query)
				if err == nil {
					return strings.TrimSpace(out)
				}
				if time.Now().After(deadline) {
					t.Fatalf("%v: %s\n%s", err, out, mustDocker(t, "logs", p.Name+"-postgres-1"))
				}
			}
		}
	}
	from, ask := server(a, "of-the-first")
	a.apply(from)
	ask("SELECT 1")
	ask("CREATE TABLE orders AS SELECT n, md5(n::text) AS sum FROM generate_series(1, 200000) n")
	ask("CREATE INDEX ON orders (sum)")
	const check = "SELECT count(*), md5(string_agg(sum, '' ORDER BY n)) FROM orders"
	want := ask(check)
	if err := a.runner().Stop(t.Context(), from.Name); err != nil {
		t.Fatal(err)
	}

	to, ask := server(b, "ignored, because the volume has its own")
	r, w := io.Pipe()
	go func() { w.CloseWithError(a.runner().ReadVolume(t.Context(), from.Name, "postgres-data", w)) }()
	if err := b.runner().WriteVolume(t.Context(), to.Name, "postgres-data", r); err != nil {
		t.Fatal(err)
	}
	b.apply(to)
	if got := ask(check); got != want || !strings.HasPrefix(got, "200000|") {
		t.Errorf("the copy has %s, want %s", got, want)
	}
	if out := mustDocker(t, "logs", to.Name+"-postgres-1"); strings.Contains(out, "not properly shut down") || strings.Contains(out, "FATAL") {
		t.Errorf("the server had to repair the copy:\n%s", out)
	}
}

package runner_test

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"bento/internal/core"
	"bento/internal/runner"
)

// What a container prints is counted in the size it has on the wire: a control
// character or a < takes six bytes there. No output may block the logs of the
// other containers on the host.
func TestOutputThatGrowsOnTheWire(t *testing.T) {
	const mib = 1 << 20
	repeat := func(n int, line string) []string { return slices.Repeat([]string{line}, n) }
	logs := map[string][]string{
		"aaaaaaaaaaaa": append(repeat(3, strings.Repeat("\x01", mib-10)), "after the noise"),
		"bbbbbbbbbbbb": append(repeat(3000, strings.Repeat("<", 3000)), "after the markup"),
		"cccccccccccc": append(repeat(9, strings.Repeat("x", mib-10)), "after the long lines"),
		"dddddddddddd": {strings.Repeat("\x1b", mib-10)},
		"eeeeeeeeeeee": {"quiet"},
	}
	var ids, inspected []string
	for i, id := range slices.Sorted(maps(logs)) { // the noisy ones started first, so they are sent first
		ids = append(ids, id)
		inspected = append(inspected, fmt.Sprintf(`{"Id":%q,"State":{"Status":"exited","StartedAt":"2026-01-02T03:04:0%dZ","FinishedAt":"2026-01-02T04:00:00Z"},
			"Config":{"Labels":{"bento.prefix":"env","bento.host":"h1","bento.env":"k3f9q2","bento.component":%q,"com.docker.compose.project":"env-a-k3f9q2","com.docker.compose.service":%q}}}`, id, i, id[:1], id[:1]))
	}
	d := &fakeDocker{answers: map[string]func(runner.Command) (string, error){
		"ps --all": says(strings.Join(ids, "\n")),
		"container inspect": func(c runner.Command) (string, error) {
			var out []string
			for i, id := range ids {
				if slices.Contains(c.Args, id) {
					out = append(out, inspected[i])
				}
			}
			return "[" + strings.Join(out, ",") + "]", nil
		},
		"logs": func(c runner.Command) (string, error) {
			var b strings.Builder
			for i, l := range logs[c.Args[len(c.Args)-1]] {
				fmt.Fprintf(&b, "2026-01-02T03:05:%02d.%09dZ %s\n", i/1000, i%1000, l)
			}
			return b.String(), nil
		},
	}}
	a := newArchive()
	a.refuseOf = ids[0]
	r := connectTo(t, a, fakeOptions(t, d))
	check := func(where, id, got, want string) {
		t.Helper()
		if text, cut := strings.CutSuffix(got, " [truncated]"); got != want && !(cut && len(text) > 100_000 && strings.HasPrefix(want, text)) {
			t.Fatalf("%s of %s: a line of %d bytes arrived as %d bytes: %.60q", where, id, len(want), len(got), got)
		}
	}
	a.eventually(t, "the logs behind one that control refuses", func() bool { return len(a.lines[ids[4]]) > 0 })
	a.note(func() { a.refuseOf = "" })
	for _, id := range ids {
		a.eventually(t, "the end of the log of "+id, func() bool { return len(a.lines[id]) >= len(logs[id]) })
		got := a.text(id)
		if len(got) != len(logs[id]) {
			t.Fatalf("%s: %d lines arrived, want %d", id, len(got), len(logs[id]))
		}
		for i, l := range got {
			check("the archive", id, l, logs[id][i])
		}

		page, err := r.Logs(t.Context(), core.LogQuery{Env: "k3f9q2", Component: id[:1], Tail: 5000})
		if err != nil || len(page.Lines) == 0 {
			t.Errorf("%s: a query returns %d lines, %v", id, len(page.Lines), err)
			continue
		}
		if page.Truncated != (len(page.Lines) < len(logs[id])) {
			t.Errorf("%s: %d of %d lines, truncated %v", id, len(page.Lines), len(logs[id]), page.Truncated)
		}
		for i, l := range page.Lines { // the newest ones
			check("a query", id, l.Text, logs[id][len(logs[id])-len(page.Lines)+i])
		}
	}
	if !slices.Equal(a.text("bbbbbbbbbbbb"), logs["bbbbbbbbbbbb"]) {
		t.Error("lines of an ordinary length were cut")
	}
}

func maps(m map[string][]string) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// A service can answer a health probe with headers that never end.
func TestHealthAnswerWithoutAnEnd(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	sent := make(chan int, 100)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				c.SetDeadline(time.Now().Add(20 * time.Second))
				total := 0
				io.WriteString(c, "HTTP/1.1 200 OK\r\n")
				for line := "X-Long: " + strings.Repeat("a", 32<<10) + "\r\n"; ; {
					n, err := io.WriteString(c, line)
					if total += n; err != nil || total > 200<<20 {
						sent <- total
						return
					}
				}
			}()
		}
	}()
	d := &fakeDocker{answers: map[string]func(runner.Command) (string, error){
		"ps --all": says("f00"),
		"container inspect": says(fmt.Sprintf(`[{"Id":"f00","State":{"Status":"running","Running":true,"StartedAt":"2026-01-02T03:04:05Z"},
			"Config":{"Labels":{"bento.prefix":"env","bento.host":"h1","bento.env":"k3f9q2","com.docker.compose.project":"env-a-k3f9q2","com.docker.compose.service":"api"}},
			"NetworkSettings":{"Ports":{"3000/tcp":[{"HostIp":"127.0.0.1","HostPort":"%d"}]}}}]`, l.Addr().(*net.TCPAddr).Port)),
	}}
	r := connect(t, fakeOptions(t, d))
	_, err = r.Apply(t.Context(), core.ApplyRequest{
		Project: core.Project{Name: "env-a-k3f9q2", Env: "k3f9q2", Compose: compose("a"),
			Services: []core.ProjectEntry{{Service: "api", Kind: core.KindService, Health: &core.Health{HTTP: "/", Port: 3000}}}},
		Values: core.Values{"api": {"TOKEN": {V: "value-of-token", Sensitive: true}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case n := <-sent:
		if n > 20<<20 {
			t.Errorf("the runner read %d MiB of headers", n>>20)
		}
	case <-time.After(30 * time.Second):
		t.Error("no probe came")
	}
}

// A check runs a program of the branch, which can print without end.
func TestCheckThatPrintsMuch(t *testing.T) {
	var used uint64
	d := &fakeDocker{answers: map[string]func(runner.Command) (string, error){
		"compose --project-name env-a-k3f9q2": func(c runner.Command) (string, error) {
			if !slices.Contains(c.Args, "run") {
				return "", nil
			}
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			part := bytes.Repeat([]byte("x"), 1<<20)
			for range 200 {
				c.Stdout.Write(part)
			}
			runtime.ReadMemStats(&after)
			used = after.TotalAlloc - before.TotalAlloc
			return "", nil
		},
	}}
	r := connect(t, fakeOptions(t, d))
	if _, err := r.Apply(t.Context(), core.ApplyRequest{
		Project: core.Project{Name: "env-a-k3f9q2", Env: "k3f9q2", Compose: compose("a"),
			Services: []core.ProjectEntry{{Service: "api", Kind: core.KindService, Precheck: []string{"check"}}}},
		Values: core.Values{"api": {"TOKEN": {V: "value-of-token", Sensitive: true}}},
	}); err != nil {
		t.Fatal(err)
	}
	if used == 0 || used > 50<<20 {
		t.Errorf("the output of a check cost %d MiB", used>>20)
	}
}

// A program may print one secret out of a value that holds more than that.
func TestPiecesOfAValueAreRedacted(t *testing.T) {
	h := newHost(t)
	p := h.project("pieces", "pppppp")
	const key, second = "first-secret-key", "second-secret-key"
	p.add(h.prefix, "api", shell(`while :; do echo "one ${URL#*key=}"; echo "two ${URL##*,}"; sleep 0.1; done`), map[string]core.Value{
		"URL": {V: "https://mail/send,key=" + key + "&next=1," + second, Sensitive: true, Pieces: []string{key, second}},
	})
	h.apply(p)
	id := mustDocker(t, "inspect", "--format", "{{.Id}}", p.container("api"))[:12]
	check := func(when string) {
		t.Helper()
		have := len(h.archive.text(id))
		h.archive.eventually(t, "lines "+when, func() bool { return len(h.archive.lines[id]) > have+10 })
		for _, l := range h.archive.text(id)[have:] {
			if strings.Contains(l, key) || strings.Contains(l, second) {
				t.Errorf("%s: a secret is in the log: %q", when, l)
				return
			}
		}
	}
	check("before a restart")
	h.stop()
	raw, err := os.ReadFile(filepath.Join(h.opts.DataDir, "projects", p.Name, "project.json"))
	if err != nil || strings.Contains(string(raw), key) || strings.Contains(string(raw), second) {
		t.Errorf("the stored record holds a secret or is missing: %v", err)
	}
	h.start()
	check("after a restart")
}

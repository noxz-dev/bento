package observe_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/observe"
)

// relay is a mail server that takes everything, except for some recipients.
type relay struct {
	addr   string
	refuse string
	got    chan delivery
}

type delivery struct {
	from string
	to   []string
	msg  *mail.Message
}

func newRelay(t *testing.T) *relay {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &relay{addr: l.Addr().String(), got: make(chan delivery, 10)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			r.serve(c)
		}
	}()
	t.Cleanup(func() { l.Close(); <-done })
	return r
}

func (r *relay) serve(c net.Conn) {
	defer c.Close()
	in := bufio.NewReader(c)
	say := func(s string) { _, _ = io.WriteString(c, s+"\r\n") }
	say("220 relay")
	var d delivery
	for {
		line, err := in.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimSpace(line)
		switch verb, rest, _ := strings.Cut(line, ":"); {
		case strings.HasPrefix(line, "EHLO"):
			say("250 relay")
		case verb == "MAIL FROM":
			d.from = rest
			say("250 ok")
		case verb == "RCPT TO":
			if r.refuse != "" && strings.Contains(rest, r.refuse) {
				say("550 unknown")
				continue
			}
			d.to = append(d.to, strings.Trim(rest, "<>"))
			say("250 ok")
		case line == "DATA":
			say("354 go on")
			var raw bytes.Buffer
			for {
				l, err := in.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				raw.WriteString(l)
			}
			d.msg, _ = mail.ReadMessage(&raw)
			r.got <- d
			say("250 ok")
		case line == "QUIT":
			say("221 bye")
			return
		default:
			say("500 what")
		}
	}
}

func (r *relay) next(t *testing.T) delivery {
	t.Helper()
	select {
	case d := <-r.got:
		if d.msg == nil {
			t.Fatal("the mail cannot be parsed")
		}
		return d
	default:
		t.Fatal("no mail arrived")
		return delivery{}
	}
}

// chat is a webhook that collects the texts.
func chat(t *testing.T, status int) (url string, texts chan string) {
	t.Helper()
	texts = make(chan string, 10)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Text string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("%s with %q: %v", r.Method, r.Header.Get("Content-Type"), err)
		}
		texts <- body.Text
		w.WriteHeader(status)
	}))
	t.Cleanup(s.Close)
	return s.URL + "/secret-path", texts
}

func notifier(t *testing.T, a config.Alerts) core.Notifier {
	t.Helper()
	n, err := observe.NewNotifier(&config.Config{BaseDomain: "envs.test", Alerts: a}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

var (
	toOperators = core.Notification{Subject: "Snapshots fail", Body: "Check the bucket."}
	toPeople    = core.Notification{Audience: "demo", To: []string{"ann@test", "ben@test"}, Subject: "Environment demo failed – again\r\nBcc: eve@test", Body: strings.Repeat("Größe ", 40) + "\n.\nend"}
)

func TestOperatorsHearOnEveryChannel(t *testing.T) {
	url, texts := chat(t, 200)
	file := filepath.Join(t.TempDir(), "hook")
	if err := os.WriteFile(file, []byte(url+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := newRelay(t)
	n := notifier(t, config.Alerts{WebhookFile: file, SMTP: r.addr, Operators: []string{"ops@test"}})
	if err := n.Notify(t.Context(), toOperators); err != nil {
		t.Fatal(err)
	}
	contains(t, <-texts, "Snapshots fail", "Check the bucket.")
	if d := r.next(t); !slices.Equal(d.to, []string{"ops@test"}) || !strings.Contains(d.from, "bento@envs.test") {
		t.Errorf("mail from %s to %v", d.from, d.to)
	}
	over := toOperators
	over.Resolved = true
	if err := n.Notify(t.Context(), over); err != nil {
		t.Fatal(err)
	}
	contains(t, <-texts, "Resolved")
	contains(t, r.next(t).msg.Header.Get("Subject"), "Resolved")
}

func TestPeopleGetAMail(t *testing.T) {
	url, texts := chat(t, 200)
	r := newRelay(t)
	n := notifier(t, config.Alerts{Webhook: url, SMTP: r.addr, From: "Bento <noreply@envs.test>", Operators: []string{"ops@test"}})
	if err := n.Notify(t.Context(), toPeople); err != nil {
		t.Fatal(err)
	}
	d := r.next(t)
	if !slices.Equal(d.to, toPeople.To) || !strings.Contains(d.from, "<noreply@envs.test>") {
		t.Errorf("mail from %s to %v", d.from, d.to)
	}
	subject, err := new(mime.WordDecoder).DecodeHeader(d.msg.Header.Get("Subject"))
	if err != nil {
		t.Fatal(err)
	}
	contains(t, subject, "failed – again Bcc: eve@test")
	if d.msg.Header.Get("Bcc") != "" {
		t.Error("the subject added a header")
	}
	body, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, d.msg.Body))
	if err != nil || strings.TrimSpace(string(body)) != toPeople.Body {
		t.Errorf("body %q, %v", body, err)
	}
	if len(texts) > 0 {
		t.Error("the chat got a message for the people")
	}
}

func TestAnEnvironmentMayBeNamedOperators(t *testing.T) {
	r := newRelay(t)
	m := toPeople
	m.Audience = "operators"
	if err := notifier(t, config.Alerts{SMTP: r.addr, Operators: []string{"ops@test"}}).Notify(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	if d := r.next(t); !slices.Equal(d.to, m.To) {
		t.Errorf("mail to %v", d.to)
	}
}

func TestPeopleHearInTheChatWithoutMail(t *testing.T) {
	url, texts := chat(t, 200)
	if err := notifier(t, config.Alerts{Webhook: url}).Notify(t.Context(), toPeople); err != nil {
		t.Fatal(err)
	}
	contains(t, <-texts, "ann@test, ben@test", "demo failed")
}

func TestOneBadRecipientDoesNotKeepOthersFromHearing(t *testing.T) {
	r := newRelay(t)
	r.refuse = "ann@test"
	m := toPeople
	m.To = []string{"no address\r\nRCPT TO:<eve@test>", "ann@test", "ben@test"}
	var log bytes.Buffer
	n, err := observe.NewNotifier(&config.Config{BaseDomain: "envs.test", Alerts: config.Alerts{SMTP: r.addr}}, slog.New(slog.NewTextHandler(&log, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Notify(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	if d := r.next(t); !slices.Equal(d.to, []string{"ben@test"}) {
		t.Errorf("mail to %v", d.to)
	}
	for _, address := range []string{"no address", "ann@test"} {
		if !strings.Contains(log.String(), address) {
			t.Errorf("the log does not name %s: %s", address, &log)
		}
	}
}

func TestDelivery(t *testing.T) {
	broken, _ := chat(t, 500)
	r := newRelay(t)
	silent, err := net.Listen("tcp", "127.0.0.1:0") // accepts and never says a word
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	for name, c := range map[string]struct {
		alerts config.Alerts
		fails  bool
	}{
		"one channel is enough":         {config.Alerts{Webhook: broken, SMTP: r.addr, Operators: []string{"ops@test"}}, false},
		"no channel took it":            {config.Alerts{Webhook: broken}, true},
		"the relay hangs":               {config.Alerts{SMTP: silent.Addr().String(), Operators: []string{"ops@test"}}, true},
		"nothing is configured":         {config.Alerts{}, true},
		"an unreachable webhook is bad": {config.Alerts{Webhook: "http://127.0.0.1:1/secret-path"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			err := notifier(t, c.alerts).Notify(ctx, toOperators)
			if (err != nil) != c.fails {
				t.Errorf("error %v, want one: %v", err, c.fails)
			}
			if err != nil && strings.Contains(err.Error(), "secret-path") {
				t.Errorf("the error shows the address: %v", err)
			}
		})
	}
}

func TestBadConfigIsRefused(t *testing.T) {
	for _, a := range []config.Alerts{{WebhookFile: "/does/not/exist"}, {SMTP: "relay:25", From: "nobody"}} {
		if _, err := observe.NewNotifier(&config.Config{BaseDomain: "envs.test", Alerts: a}, slog.Default()); err == nil {
			t.Errorf("%+v is taken", a)
		}
	}
}

func TestSystemd(t *testing.T) {
	dir, err := os.MkdirTemp("", "sd") // t.TempDir is too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "s")
	l, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	read := func(wait time.Duration) string {
		buf := make([]byte, 100)
		_ = l.SetReadDeadline(time.Now().Add(wait))
		n, _ := l.Read(buf)
		return string(buf[:n])
	}
	t.Setenv("NOTIFY_SOCKET", path)
	t.Setenv("WATCHDOG_USEC", "30000")
	t.Setenv("WATCHDOG_PID", "")
	s := observe.SystemdFromEnv()
	if err := s.Ready(); err != nil || read(time.Second) != "READY=1" {
		t.Errorf("ready was not announced: %v", err)
	}
	watch := func(s observe.Systemd, live error) (first string) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- s.Watch(ctx, func() error { return live }) }()
		first = read(200 * time.Millisecond)
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("Watch ended with %v", err)
		}
		for read(20*time.Millisecond) != "" {
		}
		return first
	}
	if got := watch(s, nil); got != "WATCHDOG=1" {
		t.Errorf("alive: got %q", got)
	}
	if got := watch(s, errors.New("stuck")); got != "" {
		t.Errorf("stuck: got %q", got)
	}
	t.Setenv("WATCHDOG_PID", "1")
	if got := watch(observe.SystemdFromEnv(), nil); got != "" {
		t.Errorf("the watchdog of another process: got %q", got)
	}
	if err := s.Stopping(); err != nil || read(time.Second) != "STOPPING=1" {
		t.Errorf("the stop was not announced: %v", err)
	}
	t.Setenv("NOTIFY_SOCKET", "")
	if err := observe.SystemdFromEnv().Ready(); err != nil {
		t.Errorf("without systemd: %v", err)
	}
}

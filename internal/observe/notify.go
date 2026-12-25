package observe

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"strings"
	"time"

	"bento/internal/config"
	"bento/internal/core"
)

// Notifier sends operator alerts to every configured channel. A message for
// the people of an environment goes to them by e-mail, or to the chat when there
// is no way to mail them. It implements core.Notifier.
type Notifier struct {
	Chat      core.Notifier // nil: none
	Mail      core.Notifier // nil: none
	Operators []string
	Log       *slog.Logger
}

// NewNotifier builds the channels that the config names.
func NewNotifier(cfg *config.Config, log *slog.Logger) (*Notifier, error) {
	n := &Notifier{Operators: cfg.Alerts.Operators, Log: log}
	hook := cfg.Alerts.Webhook
	if cfg.Alerts.WebhookFile != "" {
		var err error
		if hook, err = config.Secret(cfg.Alerts.WebhookFile, ""); err != nil {
			return nil, fmt.Errorf("read alerts.webhook_file: %w", err)
		}
		if hook == "" {
			log.Warn("alerts.webhook_file is empty, so nothing is sent to the chat", "file", cfg.Alerts.WebhookFile)
		}
	}
	if hook != "" {
		n.Chat = &Webhook{URL: hook}
	}
	if cfg.Alerts.SMTP != "" {
		address := cmp.Or(cfg.Alerts.From, "bento@"+cfg.BaseDomain)
		from, err := mail.ParseAddress(address)
		if err != nil {
			return nil, fmt.Errorf("alerts.from %q: %w", address, err)
		}
		n.Mail = &SMTP{Addr: cfg.Alerts.SMTP, From: from, Log: log}
	}
	return n, nil
}

// Notify succeeds when one channel took the message: repeating it for the sake
// of the other would send it twice to the first.
func (n *Notifier) Notify(ctx context.Context, m core.Notification) error {
	operators := m.Audience == ""
	if operators {
		m.To = n.Operators
	}
	byMail := n.Mail != nil && len(m.To) > 0
	if n.Chat == nil && !byMail {
		return core.ErrNoChannel
	}
	n.Log.Info("notification", "audience", cmp.Or(m.Audience, string(Operators)), "subject", m.Subject, "resolved", m.Resolved)
	var errs []error
	delivered := false
	try := func(c core.Notifier) bool {
		err := c.Notify(ctx, m)
		errs = append(errs, err)
		delivered = delivered || err == nil
		return err == nil
	}
	mailed := byMail && try(n.Mail)
	if n.Chat != nil && (operators || !mailed) {
		try(n.Chat)
	}
	err := errors.Join(errs...)
	if delivered && err != nil {
		n.Log.Warn("one channel did not take the notification", "subject", m.Subject, "error", err)
	}
	if delivered {
		return nil
	}
	return err
}

// Webhook posts to a chat. Slack, Teams and Mattermost read the field "text".
type Webhook struct {
	URL    string
	Client *http.Client // nil: http.DefaultClient
}

func (w *Webhook) Notify(ctx context.Context, m core.Notification) error {
	text := title(m)
	if m.Audience != "" && len(m.To) > 0 {
		text += " (for " + strings.Join(m.To, ", ") + ")"
	}
	body, _ := json.Marshal(map[string]string{"text": text + "\n" + m.Body})
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, bytes.NewReader(body))
	if err != nil {
		return errorWithout(w.URL, err)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := cmp.Or(w.Client, http.DefaultClient).Do(req)
	if err != nil {
		return errorWithout(w.URL, err)
	}
	res.Body.Close()
	if res.StatusCode >= 300 {
		return fmt.Errorf("the chat webhook answers %s", res.Status)
	}
	return nil
}

// errorWithout keeps the address out of logs, because whoever knows it can post.
func errorWithout(address string, err error) error {
	if u, ok := errors.AsType[*url.Error](err); ok {
		err = u.Err
	}
	return errors.New(strings.ReplaceAll(err.Error(), address, "the configured URL"))
}

func title(m core.Notification) string {
	if m.Resolved {
		return "bento: Resolved: " + m.Subject
	}
	return "bento: " + m.Subject
}

// SMTP sends plain text mail through a relay. It uses TLS when the relay offers it.
type SMTP struct {
	Addr string // host:port
	From *mail.Address
	Log  *slog.Logger
}

func (s *SMTP) Notify(ctx context.Context, m core.Notification) error {
	var to []*mail.Address
	for _, address := range m.To {
		// A bad address must not keep the message from the others, nor add header lines.
		a, err := mail.ParseAddress(address)
		if err != nil {
			s.Log.WarnContext(ctx, "no mail to an address that is not valid", "address", address, "error", err)
			continue
		}
		to = append(to, a)
	}
	if len(to) == 0 {
		return fmt.Errorf("no valid address among %q", m.To)
	}
	host, _, err := net.SplitHostPort(s.Addr)
	if err != nil {
		return fmt.Errorf("alerts.smtp: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", s.Addr)
	if err != nil {
		return fmt.Errorf("mail relay: %w", err)
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	if err := s.talk(conn, host, to, message(s.From, to, m, time.Now())); err != nil {
		return fmt.Errorf("mail relay: %w", err)
	}
	return nil
}

func (s *SMTP) talk(conn net.Conn, host string, to []*mail.Address, body []byte) error {
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	defer c.Close()
	if ok, _ := c.Extension("STARTTLS"); ok {
		if err := c.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}); err != nil {
			return err
		}
	}
	if err := c.Mail(s.From.Address); err != nil {
		return err
	}
	accepted := 0
	var refused error
	for _, a := range to {
		if err := c.Rcpt(a.Address); err != nil {
			s.Log.Warn("the mail relay refuses a recipient", "address", a.Address, "error", err)
			refused = err
			continue
		}
		accepted++
	}
	if accepted == 0 {
		return refused
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(body); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	_ = c.Quit() // the relay has taken the message already
	return nil
}

func message(from *mail.Address, to []*mail.Address, m core.Notification, at time.Time) []byte {
	var names []string
	for _, a := range to {
		names = append(names, a.String())
	}
	var b bytes.Buffer
	for _, h := range [][2]string{
		{"From", from.String()}, {"To", strings.Join(names, ", ")},
		{"Subject", mime.QEncoding.Encode("utf-8", strings.Join(strings.Fields(title(m)), " "))},
		{"Date", at.Format(time.RFC1123Z)}, {"Auto-Submitted", "auto-generated"}, {"MIME-Version", "1.0"},
		{"Content-Type", "text/plain; charset=utf-8"}, {"Content-Transfer-Encoding", "base64"},
	} {
		b.WriteString(h[0] + ": " + h[1] + "\r\n")
	}
	b.WriteString("\r\n")
	raw := base64.StdEncoding.EncodeToString([]byte(m.Body + "\n"))
	for len(raw) > 76 {
		b.WriteString(raw[:76] + "\r\n")
		raw = raw[76:]
	}
	b.WriteString(raw + "\r\n")
	return b.Bytes()
}

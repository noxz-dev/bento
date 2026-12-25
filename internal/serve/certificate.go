package serve

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"os"
	"sync/atomic"
	"time"

	"bento/internal/config"
)

const certificateEvery = 30 * time.Second

// certificate serves the files of the config and takes over new ones, so that a
// renewal needs no restart.
type certificate struct {
	files   config.Certificate
	current atomic.Pointer[tls.Certificate]
	stamp   string // of the files that current was read from
	problem string // the last one logged
}

func loadCertificate(files config.Certificate) (*certificate, error) {
	c := &certificate{files: files}
	return c, c.reload()
}

func (c *certificate) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return c.current.Load(), nil
}

func (c *certificate) ends() time.Time { return c.current.Load().Leaf.NotAfter }

func (c *certificate) watch(ctx context.Context) {
	tick := time.NewTicker(certificateEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			c.refresh()
		}
	}
}

// refresh keeps the current certificate while the files are unusable, for
// example because only one of the two is replaced yet, and tries again later.
func (c *certificate) refresh() {
	before := c.stamp
	if err := c.reload(); err != nil {
		if c.problem != err.Error() {
			slog.Error("the new certificate is not used", "error", err, "current_ends", c.ends())
		}
		c.problem = err.Error()
		return
	}
	c.problem = ""
	if c.stamp != before {
		slog.Info("new certificate in use", "ends", c.ends())
	}
}

func (c *certificate) reload() error {
	// Taken first: files that change while they are read get another look.
	stamp := ""
	for _, path := range []string{c.files.Cert, c.files.Key} {
		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("certificate: %w", err)
		}
		stamp += fmt.Sprint(info.ModTime().UnixNano(), info.Size(), " ")
	}
	if stamp == c.stamp {
		return nil
	}
	pair, err := tls.LoadX509KeyPair(c.files.Cert, c.files.Key)
	if err != nil {
		return fmt.Errorf("certificate: %w", err)
	}
	if pair.Leaf == nil {
		if pair.Leaf, err = x509.ParseCertificate(pair.Certificate[0]); err != nil {
			return fmt.Errorf("certificate: %w", err)
		}
	}
	// An expired file never replaces a certificate that still works.
	if now, old := time.Now(), c.current.Load(); old != nil && now.After(pair.Leaf.NotAfter) && now.Before(old.Leaf.NotAfter) {
		return fmt.Errorf("certificate: %s expired on %s", c.files.Cert, pair.Leaf.NotAfter.Format(time.DateOnly))
	}
	c.current.Store(&pair)
	c.stamp = stamp
	return nil
}

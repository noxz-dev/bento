package local

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"bento/internal/core"
)

// certificates adds the authorities behind the https addresses of the services
// in s.Unchecked to s.CA, as this machine trusts them. The company's own authority
// is installed here, but not in the image that forwards to the shared services. A
// service that does not answer stays in s.Unchecked, for the next up.
func certificates(ctx context.Context, s *Spec) error {
	chains, errs := make([][][]*x509.Certificate, len(s.Unchecked)), make([]error, len(s.Unchecked))
	var wg sync.WaitGroup
	for i, name := range s.Unchecked {
		wg.Go(func() { chains[i], errs[i] = chainsOf(ctx, s.Bundle.Shared[name]) })
	}
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var silent []string
	for i, name := range s.Unchecked {
		if bad, ok := errs[i].(*tls.CertificateVerificationError); ok {
			return core.Wrap(core.ReasonInvalidRequest, bad.Err, "this machine does not trust the certificate of %s at %s", name, s.Bundle.Shared[name])
		}
		if errs[i] != nil {
			silent = append(silent, name)
		}
		for _, chain := range chains[i] {
			root := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: chain[len(chain)-1].Raw}))
			if !strings.Contains(s.CA, root) {
				s.CA += root
			}
		}
	}
	s.Unchecked = silent
	return nil
}

// chainsOf asks an https address for its certificate. Any other address has none.
func chainsOf(ctx context.Context, address string) ([][]*x509.Certificate, error) {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "https" {
		return nil, nil
	}
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "443")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := (&tls.Dialer{}).DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return conn.(*tls.Conn).ConnectionState().VerifiedChains, nil
}

package local

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"fmt"
	"maps"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"bento/internal/core"
)

// certificates returns the authorities behind the https addresses, as this
// machine trusts them. The company's own authority is installed here, but not in
// the image that forwards to the shared services. An address that does not
// answer now may do so later, so it is no error.
func certificates(ctx context.Context, addresses map[string]string) (string, error) {
	var out strings.Builder
	seen := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(addresses)) {
		u, err := url.Parse(addresses[name])
		if err != nil || u.Scheme != "https" {
			continue
		}
		host := u.Host
		if u.Port() == "" {
			host = net.JoinHostPort(u.Hostname(), "443")
		}
		dial, cancel := context.WithTimeout(ctx, 5*time.Second)
		conn, err := (&tls.Dialer{}).DialContext(dial, "tcp", host)
		cancel()
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if bad, ok := err.(*tls.CertificateVerificationError); ok {
			return "", core.Wrap(core.ReasonInvalidRequest, bad.Err, "this machine does not trust the certificate of %s at %s", name, u.Host)
		}
		if err != nil {
			continue
		}
		for _, chain := range conn.(*tls.Conn).ConnectionState().VerifiedChains {
			root := chain[len(chain)-1]
			if !seen[string(root.Raw)] {
				seen[string(root.Raw)] = true
				fmt.Fprintf(&out, "%s", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.Raw}))
			}
		}
		conn.Close()
	}
	return out.String(), nil
}

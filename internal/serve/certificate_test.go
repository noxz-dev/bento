package serve

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"bento/internal/config"
)

func pair(t *testing.T, serial int64, end time.Time) (cert, key []byte) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: end, DNSNames: []string{"bento.test"}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw})
}

func TestARenewedCertificateNeedsNoRestart(t *testing.T) {
	dir := t.TempDir()
	files := config.Certificate{Cert: filepath.Join(dir, "tls.crt"), Key: filepath.Join(dir, "tls.key")}
	changes := 0
	put := func(path string, content []byte) {
		t.Helper()
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		changes++ // two writes may fall into one tick of the file system's clock
		at := time.Now().Add(time.Duration(changes) * time.Second)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	soon, later := time.Now().Add(time.Hour), time.Now().Add(1000*time.Hour)

	if _, err := loadCertificate(files); err == nil {
		t.Fatal("started without a certificate")
	}
	cert, key := pair(t, 1, soon)
	put(files.Cert, cert)
	put(files.Key, key)
	c, err := loadCertificate(files)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{TLSConfig: &tls.Config{GetCertificate: c.get}}
	go server.ServeTLS(listener, "", "")
	defer server.Close()
	serves := func(want int64, when string) {
		t.Helper()
		c.refresh()
		conn, err := tls.Dial("tcp", listener.Addr().String(), &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2"}})
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		defer conn.Close()
		state := conn.ConnectionState()
		if got := state.PeerCertificates[0].SerialNumber.Int64(); got != want || state.NegotiatedProtocol != "h2" {
			t.Errorf("%s: certificate %d over %q, want %d", when, got, state.NegotiatedProtocol, want)
		}
	}
	serves(1, "at the start")

	cert, key = pair(t, 2, later)
	put(files.Cert, cert)
	serves(1, "with only one file replaced")
	put(files.Key, key)
	serves(2, "after the renewal")
	if !c.ends().After(soon) {
		t.Errorf("ends %s", c.ends())
	}

	expired, expiredKey := pair(t, 3, time.Now().Add(-time.Hour))
	put(files.Cert, expired)
	put(files.Key, expiredKey)
	serves(2, "with an expired one")
	if err := os.Remove(files.Cert); err != nil {
		t.Fatal(err)
	}
	serves(2, "without the file")
}

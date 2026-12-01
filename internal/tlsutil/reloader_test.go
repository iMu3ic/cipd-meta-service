package tlsutil

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type keyPair struct {
	certPEM []byte
	keyPEM  []byte
}

// newKeyPair makes a self-signed certificate for 127.0.0.1.
func newKeyPair(t *testing.T, serial int64, notAfter time.Time) keyPair {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "cipd-meta-service test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return keyPair{
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyPEM:  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	}
}

// install writes the pair to the files and gives them the modification time
// mod, so that a change is seen even on file systems with coarse timestamps.
func install(t *testing.T, certFile, keyFile string, kp keyPair, mod time.Time) {
	t.Helper()
	for file, data := range map[string][]byte{certFile: kp.certPEM, keyFile: kp.keyPEM} {
		if err := os.WriteFile(file, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(file, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
}

type setup struct {
	certFile string
	keyFile  string
	reloader *Reloader
	url      string
	client   *http.Client
	start    time.Time
}

// newSetup serves a trivial handler over TLS with a Reloader and returns a
// client that trusts the given certificates.
func newSetup(t *testing.T, first keyPair, trusted ...keyPair) *setup {
	t.Helper()
	dir := t.TempDir()
	s := &setup{
		certFile: filepath.Join(dir, "cert.pem"),
		keyFile:  filepath.Join(dir, "key.pem"),
		start:    time.Now().Add(-time.Minute),
	}
	install(t, s.certFile, s.keyFile, first, s.start)
	var err error
	if s.reloader, err = NewReloader(s.certFile, s.keyFile); err != nil {
		t.Fatal(err)
	}

	ln, err := tls.Listen("tcp", "127.0.0.1:0", s.reloader.Config())
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	s.url = "https://" + ln.Addr().String()

	pool := x509.NewCertPool()
	for _, kp := range append([]keyPair{first}, trusted...) {
		pool.AppendCertsFromPEM(kp.certPEM)
	}
	s.client = &http.Client{Transport: &http.Transport{
		TLSClientConfig:   &tls.Config{RootCAs: pool},
		DisableKeepAlives: true,
	}}
	return s
}

// serial returns the serial number of the certificate the server presents.
func (s *setup) serial(t *testing.T) int64 {
	t.Helper()
	resp, err := s.client.Get(s.url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.TLS.PeerCertificates[0].SerialNumber.Int64()
}

func TestServesTheCertificate(t *testing.T) {
	a := newKeyPair(t, 1, time.Now().Add(time.Hour))
	s := newSetup(t, a)
	if got := s.serial(t); got != 1 {
		t.Fatalf("serial %d, want 1", got)
	}
	if got := s.reloader.NotAfter(); got.IsZero() || time.Until(got) <= 0 {
		t.Fatalf("NotAfter = %v", got)
	}
}

func TestOldTLSVersionIsRefused(t *testing.T) {
	a := newKeyPair(t, 1, time.Now().Add(time.Hour))
	s := newSetup(t, a)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(a.certPEM)
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{
			RootCAs:    pool,
			MinVersion: tls.VersionTLS10,
			MaxVersion: tls.VersionTLS11,
		},
	}}
	if resp, err := client.Get(s.url); err == nil {
		resp.Body.Close()
		t.Fatal("a TLS 1.1 client must be refused")
	}
}

func TestReloadWithoutChange(t *testing.T) {
	a := newKeyPair(t, 1, time.Now().Add(time.Hour))
	s := newSetup(t, a)
	if changed, err := s.reloader.Reload(); changed || err != nil {
		t.Fatalf("Reload = %v, %v; want false, nil", changed, err)
	}
}

func TestReloadPicksUpANewCertificate(t *testing.T) {
	a := newKeyPair(t, 1, time.Now().Add(time.Hour))
	b := newKeyPair(t, 2, time.Now().Add(2*time.Hour))
	s := newSetup(t, a, b)

	install(t, s.certFile, s.keyFile, b, s.start.Add(time.Minute))
	if changed, err := s.reloader.Reload(); !changed || err != nil {
		t.Fatalf("Reload = %v, %v; want true, nil", changed, err)
	}
	if got := s.serial(t); got != 2 {
		t.Fatalf("serial %d, want 2", got)
	}
	if changed, err := s.reloader.Reload(); changed || err != nil {
		t.Fatalf("second Reload = %v, %v; want false, nil", changed, err)
	}
}

func TestReloadKeepsTheOldCertificateOnBadFiles(t *testing.T) {
	a := newKeyPair(t, 1, time.Now().Add(time.Hour))
	s := newSetup(t, a)

	bad := keyPair{certPEM: []byte("not a certificate"), keyPEM: []byte("not a key")}
	install(t, s.certFile, s.keyFile, bad, s.start.Add(time.Minute))
	if changed, err := s.reloader.Reload(); changed || err == nil {
		t.Fatalf("Reload = %v, %v; want false and an error", changed, err)
	}
	if got := s.serial(t); got != 1 {
		t.Fatalf("serial %d, want the old certificate 1", got)
	}
}

func TestHalfFinishedReplacementIsRetried(t *testing.T) {
	a := newKeyPair(t, 1, time.Now().Add(time.Hour))
	b := newKeyPair(t, 2, time.Now().Add(2*time.Hour))
	s := newSetup(t, a, b)

	// The new certificate arrives first, the matching key a moment later.
	if err := os.WriteFile(s.certFile, b.certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	later := s.start.Add(time.Minute)
	if err := os.Chtimes(s.certFile, later, later); err != nil {
		t.Fatal(err)
	}
	if _, err := s.reloader.Reload(); err == nil {
		t.Fatal("expected an error for a certificate that does not match the key")
	}
	if got := s.serial(t); got != 1 {
		t.Fatalf("serial %d, want 1 while the replacement is incomplete", got)
	}

	if err := os.WriteFile(s.keyFile, b.keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	evenLater := s.start.Add(2 * time.Minute)
	if err := os.Chtimes(s.keyFile, evenLater, evenLater); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.reloader.Reload(); !changed || err != nil {
		t.Fatalf("Reload = %v, %v; want true, nil", changed, err)
	}
	if got := s.serial(t); got != 2 {
		t.Fatalf("serial %d, want 2", got)
	}
}

func TestMismatchedPairFailsAtStart(t *testing.T) {
	a := newKeyPair(t, 1, time.Now().Add(time.Hour))
	b := newKeyPair(t, 2, time.Now().Add(time.Hour))
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	install(t, certFile, keyFile, keyPair{certPEM: a.certPEM, keyPEM: b.keyPEM}, time.Now())
	if _, err := NewReloader(certFile, keyFile); err == nil {
		t.Fatal("expected an error")
	}
}

func TestMissingFilesFailAtStart(t *testing.T) {
	dir := t.TempDir()
	if _, err := NewReloader(filepath.Join(dir, "no.pem"), filepath.Join(dir, "no.key")); err == nil {
		t.Fatal("expected an error")
	}
}

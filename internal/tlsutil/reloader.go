// Package tlsutil serves TLS with a certificate that can be replaced without a
// restart.
package tlsutil

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Reloader holds a TLS certificate loaded from a pair of PEM files and picks up
// a replacement when the files change.
type Reloader struct {
	certFile string
	keyFile  string

	mu      sync.Mutex // serializes Reload and guards the two times below
	certMod time.Time
	keyMod  time.Time

	current atomic.Pointer[tls.Certificate]
}

// NewReloader loads the certificate. It fails if the files are missing or do
// not form a valid pair, so a broken setup stops the service at start.
func NewReloader(certFile, keyFile string) (*Reloader, error) {
	r := &Reloader{certFile: certFile, keyFile: keyFile}
	var err error
	if r.certMod, r.keyMod, err = r.modTimes(); err != nil {
		return nil, err
	}
	if err := r.load(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *Reloader) modTimes() (cert, key time.Time, err error) {
	// Stat follows symbolic links, so a symlink swap (as Kubernetes does for
	// mounted secrets) changes the time as well.
	ci, err := os.Stat(r.certFile)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	ki, err := os.Stat(r.keyFile)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	return ci.ModTime(), ki.ModTime(), nil
}

func (r *Reloader) load() error {
	cert, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		return fmt.Errorf("loading TLS key pair: %w", err)
	}
	r.current.Store(&cert)
	return nil
}

// Reload re-reads the files if either of them changed since the last attempt.
// It reports whether a new certificate is now in use. On error the previous
// certificate stays in use. A half-finished replacement (a new certificate
// with the old key) is such an error and is retried when the files change
// again.
func (r *Reloader) Reload() (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cm, km, err := r.modTimes()
	if err != nil {
		return false, err
	}
	if cm.Equal(r.certMod) && km.Equal(r.keyMod) {
		return false, nil
	}
	r.certMod, r.keyMod = cm, km
	if err := r.load(); err != nil {
		return false, err
	}
	return true, nil
}

// GetCertificate is for tls.Config.GetCertificate.
func (r *Reloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return r.current.Load(), nil
}

// Config returns a server configuration that always uses the current
// certificate. TLS versions below 1.2 are refused.
func (r *Reloader) Config() *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: r.GetCertificate,
	}
}

// NotAfter returns when the current certificate expires, or the zero time if
// it cannot be determined.
func (r *Reloader) NotAfter() time.Time {
	cert := r.current.Load()
	if cert == nil || len(cert.Certificate) == 0 {
		return time.Time{}
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return time.Time{}
	}
	return leaf.NotAfter
}

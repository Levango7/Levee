package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/metrics"
)

const serverCertWarnWindow = 30 * 24 * time.Hour

// certReloader holds the certificate currently served and reloads it from the
// same cert/key paths. GetCertificate is safe for concurrent handshakes; the
// atomic pointer swap means an in-flight handshake keeps the old cert while
// the next connection sees the new one.
type certReloader struct {
	certPath string
	keyPath  string
	current  atomic.Pointer[tls.Certificate]
	mu       sync.Mutex
	serial   string
}

func newCertReloader(certPath, keyPath string) *certReloader {
	return &certReloader{certPath: certPath, keyPath: keyPath}
}

// loadServerCertificate reads, parses and validates one server identity. It is
// shared by startup and reload so both enforce the same expiry rules.
func loadServerCertificate(certPath, keyPath string) (tls.Certificate, *x509.Certificate, error) {
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("load x509 key pair: %w", err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("parse server certificate: %w", err)
	}
	cert.Leaf = leaf
	now := time.Now().UTC()
	if !leaf.NotAfter.After(now) {
		return tls.Certificate{}, nil, fmt.Errorf("server TLS certificate expired at %s", leaf.NotAfter.UTC().Format(time.RFC3339))
	}
	if leaf.NotAfter.Before(now.Add(serverCertWarnWindow)) {
		log.Warn("server TLS certificate expires within 30 days",
			"not_after", leaf.NotAfter.UTC().Format(time.RFC3339),
			"days_left", int(leaf.NotAfter.Sub(now).Hours()/24))
	}
	return cert, leaf, nil
}

// loadTLSConfig is the startup-only form used by tests and callers that do not
// need reload. Production serve uses loadReloadableTLSConfig.
func loadTLSConfig(certPath, keyPath string) (*tls.Config, error) {
	if certPath == "" && keyPath == "" {
		return nil, nil
	}
	if certPath == "" || keyPath == "" {
		return nil, errors.New("tls-cert and tls-key must both be supplied together")
	}
	cert, leaf, err := loadServerCertificate(certPath, keyPath)
	if err != nil {
		return nil, err
	}
	metrics.Default.SetTLSCertExpiry(leaf.NotAfter)
	return &tls.Config{Certificates: []tls.Certificate{cert}}, nil
}

// loadReloadableTLSConfig installs a GetCertificate callback so serve can swap
// the identity without closing listeners. The initial load still fails closed
// on an expired or malformed certificate, exactly like loadTLSConfig.
func loadReloadableTLSConfig(certPath, keyPath string) (*tls.Config, *certReloader, error) {
	if certPath == "" && keyPath == "" {
		return nil, nil, nil
	}
	if certPath == "" || keyPath == "" {
		return nil, nil, errors.New("tls-cert and tls-key must both be supplied together")
	}
	r := newCertReloader(certPath, keyPath)
	if err := r.reload(); err != nil {
		return nil, nil, err
	}
	cfg := &tls.Config{
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			cert := r.current.Load()
			if cert == nil {
				return nil, errors.New("server TLS certificate is not loaded")
			}
			return cert, nil
		},
	}
	return cfg, r, nil
}

// reload reads the configured paths and atomically publishes the new identity.
// Failure leaves the previous certificate in place: a bad rotation attempt must
// not take a working listener down.
func (r *certReloader) reload() error {
	cert, leaf, err := loadServerCertificate(r.certPath, r.keyPath)
	if err != nil {
		return err
	}
	r.mu.Lock()
	changed := r.serial != "" && r.serial != leaf.SerialNumber.String()
	r.serial = leaf.SerialNumber.String()
	r.current.Store(&cert)
	r.mu.Unlock()
	metrics.Default.SetTLSCertExpiry(leaf.NotAfter)
	if changed {
		log.Info("server TLS certificate reloaded",
			"serial", leaf.SerialNumber.String(),
			"not_after", leaf.NotAfter.UTC().Format(time.RFC3339))
	}
	return nil
}

// Start polls the certificate files until the process exits. <=0 disables the
// loop; the caller decides whether reload is enabled.
func (r *certReloader) Start(interval time.Duration) {
	if r == nil || interval <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			if err := r.reload(); err != nil {
				log.Warn("server TLS certificate reload failed; keeping the previous identity", "error", err)
			}
		}
	}()
}

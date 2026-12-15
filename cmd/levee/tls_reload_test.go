package main

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/metrics"
)

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	raw, err := os.ReadFile(from)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(to, raw, 0o600))
}

func servedLeaf(t *testing.T, cfg *tls.Config) *x509.Certificate {
	t.Helper()
	require.NotNil(t, cfg)
	cert, err := cfg.GetCertificate(nil)
	require.NoError(t, err)
	require.NotNil(t, cert)
	require.NotNil(t, cert.Leaf)
	return cert.Leaf
}

func TestServerCertificateReloadSwapsIdentityWithoutFailingClosed(t *testing.T) {
	now := time.Now()
	certPath, keyPath := writeSelfSignedServerCert(t, now.Add(-time.Hour), now.Add(24*time.Hour))
	cfg, reloader, err := loadReloadableTLSConfig(certPath, keyPath)
	require.NoError(t, err)
	require.NotNil(t, reloader)
	first := servedLeaf(t, cfg)
	assert.Equal(t, first.NotAfter.Unix(), metrics.Default.TLSCertExpiry())

	// A new identity written to the same paths is picked up by reload.
	newCert, newKey := writeSelfSignedServerCert(t, now.Add(-time.Hour), now.Add(48*time.Hour))
	copyFile(t, newCert, certPath)
	copyFile(t, newKey, keyPath)
	require.NoError(t, reloader.reload())

	second := servedLeaf(t, cfg)
	assert.NotEqual(t, first.SerialNumber.String(), second.SerialNumber.String(),
		"reload must serve the new certificate serial")
	assert.Equal(t, second.NotAfter.Unix(), metrics.Default.TLSCertExpiry(),
		"the expiry gauge must follow the identity actually being served")
}

func TestServerCertificateReloadRejectsExpiredIdentityAndKeepsPrevious(t *testing.T) {
	now := time.Now()
	certPath, keyPath := writeSelfSignedServerCert(t, now.Add(-time.Hour), now.Add(24*time.Hour))
	cfg, reloader, err := loadReloadableTLSConfig(certPath, keyPath)
	require.NoError(t, err)
	served := servedLeaf(t, cfg)

	expiredCert, expiredKey := writeSelfSignedServerCert(t, now.Add(-2*time.Hour), now.Add(-time.Hour))
	copyFile(t, expiredCert, certPath)
	copyFile(t, expiredKey, keyPath)

	err = reloader.reload()
	require.ErrorContains(t, err, "expired")
	assert.Equal(t, served.SerialNumber.String(), servedLeaf(t, cfg).SerialNumber.String(),
		"a failed reload must keep the working certificate in place")
}

func handshakeSerial(t *testing.T, addr string, roots *x509.CertPool) string {
	t.Helper()
	conn, err := tls.Dial("tcp", addr, &tls.Config{
		RootCAs:    roots,
		ServerName: "levee-test-server",
		MinVersion: tls.VersionTLS12,
	})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NotEmpty(t, conn.ConnectionState().PeerCertificates)
	return conn.ConnectionState().PeerCertificates[0].SerialNumber.String()
}

func TestServerCertificateReloadKeepsListenerServing(t *testing.T) {
	now := time.Now()
	certPath, keyPath := writeSelfSignedServerCert(t, now.Add(-time.Hour), now.Add(24*time.Hour))
	cfg, reloader, err := loadReloadableTLSConfig(certPath, keyPath)
	require.NoError(t, err)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.TLS = cfg
	srv.StartTLS()
	defer srv.Close()
	addr := srv.Listener.Addr().String()
	roots := x509.NewCertPool()
	roots.AddCert(servedLeaf(t, cfg))
	first := handshakeSerial(t, addr, roots)

	newCert, newKey := writeSelfSignedServerCert(t, now.Add(-time.Hour), now.Add(72*time.Hour))
	copyFile(t, newCert, certPath)
	copyFile(t, newKey, keyPath)
	require.NoError(t, reloader.reload())
	roots.AddCert(servedLeaf(t, cfg))

	second := handshakeSerial(t, addr, roots)
	assert.NotEqual(t, first, second,
		"the same listener must present the rotated serial after reload")
}

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testCAPEM(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "levee-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestGatewayTLSConfigDisabledWithoutClientCA(t *testing.T) {
	base := &tls.Config{Certificates: []tls.Certificate{{}}}
	cfg, err := gatewayTLSConfig(base, "")
	require.NoError(t, err)
	assert.Nil(t, cfg)
}

func TestGatewayTLSConfigRequiresServerCertificate(t *testing.T) {
	_, err := gatewayTLSConfig(nil, "ca.pem")
	require.ErrorContains(t, err, "requires --tls-cert")
}

func TestGatewayTLSConfigVerifiesClientCertsIfGiven(t *testing.T) {
	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.pem")
	require.NoError(t, os.WriteFile(caPath, testCAPEM(t), 0o600))

	base := &tls.Config{Certificates: []tls.Certificate{{}}}
	cfg, err := gatewayTLSConfig(base, caPath)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal(t, tls.VerifyClientCertIfGiven, cfg.ClientAuth)
	assert.NotNil(t, cfg.ClientCAs)
	assert.GreaterOrEqual(t, cfg.MinVersion, uint16(tls.VersionTLS12))
}

func TestGatewayTLSConfigRejectsInvalidCA(t *testing.T) {
	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.pem")
	require.NoError(t, os.WriteFile(caPath, []byte("not a certificate"), 0o600))

	base := &tls.Config{Certificates: []tls.Certificate{{}}}
	_, err := gatewayTLSConfig(base, caPath)
	require.ErrorContains(t, err, "contains no certificates")
}

func writeSelfSignedServerCert(t *testing.T, notBefore, notAfter time.Time) (certPath, keyPath string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "levee-test-server"},
		DNSNames:              []string{"levee-test-server"},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	dir := t.TempDir()
	certPath = filepath.Join(dir, "server.pem")
	keyPath = filepath.Join(dir, "server.key")
	require.NoError(t, os.WriteFile(certPath,
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyPath,
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600))
	return certPath, keyPath
}

func TestLoadTLSConfigRejectsExpiredServerCertificate(t *testing.T) {
	now := time.Now()
	certPath, keyPath := writeSelfSignedServerCert(t, now.Add(-2*time.Hour), now.Add(-time.Hour))

	_, err := loadTLSConfig(certPath, keyPath)
	require.ErrorContains(t, err, "server TLS certificate expired",
		"an expired server identity must fail at startup, not at the first TLS handshake")
}

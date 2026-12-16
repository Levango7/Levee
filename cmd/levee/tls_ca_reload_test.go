package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type testClientCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestClientCA(t *testing.T, serial int64) *testClientCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		Subject:               pkix.Name{CommonName: "client-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testClientCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

func (ca *testClientCA) clientCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func writeCAPEM(t *testing.T, path string, pems ...[]byte) {
	t.Helper()
	var all []byte
	for _, p := range pems {
		all = append(all, p...)
	}
	require.NoError(t, os.WriteFile(path, all, 0o600))
}

func dialClient(t *testing.T, url string, roots *x509.CertPool, cert tls.Certificate) error {
	t.Helper()
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			RootCAs:      roots,
			ServerName:   "levee-test-server",
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		}},
	}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	return nil
}

func TestGatewayClientCAHotReloadAcceptsRotatedClientCert(t *testing.T) {
	now := time.Now()
	serverCertPath, serverKeyPath := writeSelfSignedServerCert(t, now.Add(-time.Hour), now.Add(24*time.Hour))
	serverPair, err := tls.LoadX509KeyPair(serverCertPath, serverKeyPath)
	require.NoError(t, err)
	serverLeaf, err := x509.ParseCertificate(serverPair.Certificate[0])
	require.NoError(t, err)
	serverRoots := x509.NewCertPool()
	serverRoots.AddCert(serverLeaf)

	caA := newTestClientCA(t, 1)
	caB := newTestClientCA(t, 2)
	caPath := filepath.Join(t.TempDir(), "client-ca.pem")
	writeCAPEM(t, caPath, caA.pem)

	gwCfg, reloader, err := gatewayTLSConfigReloadable(&tls.Config{Certificates: []tls.Certificate{serverPair}}, caPath)
	require.NoError(t, err)
	require.NotNil(t, reloader)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.TLS = gwCfg
	srv.StartTLS()
	defer srv.Close()
	addr := srv.URL

	clientA := caA.clientCert(t)
	clientB := caB.clientCert(t)
	require.NoError(t, dialClient(t, addr, serverRoots, clientA))
	require.Error(t, dialClient(t, addr, serverRoots, clientB),
		"a certificate from an untrusted CA must be refused before reload")

	// Overlap: trust old and new during the rotation window.
	writeCAPEM(t, caPath, caA.pem, caB.pem)
	require.NoError(t, reloader.reload())
	require.NoError(t, dialClient(t, addr, serverRoots, clientA))
	require.NoError(t, dialClient(t, addr, serverRoots, clientB))

	// Converge to the new CA; the old identity is now refused without a restart.
	writeCAPEM(t, caPath, caB.pem)
	require.NoError(t, reloader.reload())
	require.Error(t, dialClient(t, addr, serverRoots, clientA))
	require.NoError(t, dialClient(t, addr, serverRoots, clientB))
}

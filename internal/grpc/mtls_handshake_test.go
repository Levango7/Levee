package grpc

// mtls_handshake_test.go proves the production path end to end: a real TLS
// handshake with a client certificate signed by the configured CA, no bearer
// token, and the tenant taken from the certificate claim. Synthetic
// tls.ConnectionState tests above cover parsing; this one covers the listener.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/tenant"
)

type testPKI struct {
	caCert *x509.Certificate
	caKey  *ecdsa.PrivateKey
	caPEM  []byte
}

func pemCert(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func newTestPKI(t *testing.T) *testPKI {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "levee-mtls-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testPKI{caCert: cert, caKey: key, caPEM: pemCert(der)}
}

func (p *testPKI) leaf(t *testing.T, server bool, uris ...string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "levee-mtls-test-leaf"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	if server {
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		tmpl.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
	}
	for _, raw := range uris {
		u, err := url.Parse(raw)
		require.NoError(t, err)
		tmpl.URIs = append(tmpl.URIs, u)
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.caCert, &key.PublicKey, p.caKey)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestGatewayMTLSHandshakeUsesCertificateTenant(t *testing.T) {
	pki := newTestPKI(t)
	serverCert := pki.leaf(t, true)
	clientCert := pki.leaf(t, false, "spiffe://levee/tenant/acme/service/opsmesh")
	badClaimCert := pki.leaf(t, false, "spiffe://levee/service/other")

	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(pki.caPEM))

	var gotSubject, gotTenant string
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSubject = SubjectFromContext(r.Context())
		gotTenant, _ = tenant.TenantFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	})
	gw := &Gateway{cfg: ServeGatewayConfig{
		// A named token keeps the bearer path enabled, so a missing client
		// certificate cannot accidentally pass through demo admission.
		AuthTokens:      []TokenIdentity{{Token: "bearer-ok", Subject: "service:other", Tenant: "acme"}},
		MTLSTrustDomain: "levee",
	}}
	srv := httptest.NewUnstartedServer(gw.authMiddleware(h))
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{serverCert},
		ClientCAs:    pool,
		ClientAuth:   tls.VerifyClientCertIfGiven,
		MinVersion:   tls.VersionTLS12,
	}
	srv.StartTLS()
	defer srv.Close()

	client := func(cert *tls.Certificate) *http.Client {
		cfg := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
		if cert != nil {
			cfg.Certificates = []tls.Certificate{*cert}
		}
		return &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}, Timeout: 5 * time.Second}
	}
	do := func(c *http.Client, token string) int {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/ai-change/proposals", nil)
		require.NoError(t, err)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := c.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode
	}

	assert.Equal(t, http.StatusOK, do(client(&clientCert), ""))
	assert.Equal(t, AIProposalServiceSubject, gotSubject)
	assert.Equal(t, "acme", gotTenant)

	assert.Equal(t, http.StatusForbidden, do(client(&badClaimCert), ""))
	assert.Equal(t, http.StatusUnauthorized, do(client(nil), ""))
	assert.Equal(t, http.StatusOK, do(client(nil), "bearer-ok"))
}

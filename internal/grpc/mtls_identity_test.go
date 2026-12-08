package grpc

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/tenant"
)

func certWithURIs(t *testing.T, uris ...string) *x509.Certificate {
	t.Helper()
	parsed := make([]*url.URL, 0, len(uris))
	for _, raw := range uris {
		u, err := url.Parse(raw)
		require.NoError(t, err)
		parsed = append(parsed, u)
	}
	return &x509.Certificate{URIs: parsed}
}

func TestIdentityFromServiceCertificate(t *testing.T) {
	cert := certWithURIs(t, "spiffe://levee/tenant/acme/service/opsmesh")
	id, err := identityFromServiceCertificate(cert, "levee")
	require.NoError(t, err)
	assert.Equal(t, AIProposalServiceSubject, id.Subject)
	assert.Equal(t, "acme", id.Tenant)
	assert.Equal(t, credentialSourceMTLS, id.Source)
}

func TestIdentityFromServiceCertificateRejectsBadClaims(t *testing.T) {
	cases := map[string]*x509.Certificate{
		"no tenant URI":  certWithURIs(t, "spiffe://levee/service/opsmesh"),
		"wrong service":  certWithURIs(t, "spiffe://levee/tenant/acme/service/other"),
		"extra segment":  certWithURIs(t, "spiffe://levee/tenant/acme/service/opsmesh/extra"),
		"invalid tenant": certWithURIs(t, "spiffe://levee/tenant/Acme/service/opsmesh"),
		"empty tenant":   certWithURIs(t, "spiffe://levee/tenant//service/opsmesh"),
		"two tenants":    certWithURIs(t, "spiffe://levee/tenant/a/service/opsmesh", "spiffe://levee/tenant/b/service/opsmesh"),
		"wrong domain":   certWithURIs(t, "spiffe://staging/tenant/acme/service/opsmesh"),
	}
	for name, cert := range cases {
		_, err := identityFromServiceCertificate(cert, "levee")
		assert.Error(t, err, name)
	}
}

func TestMTLSIdentityFromRequestDistinguishesAbsentAndInvalid(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/ai-change/proposals", nil)
	_, present, err := mtlsIdentityFromRequest(req, "levee")
	assert.False(t, present)
	assert.NoError(t, err)

	leaf := certWithURIs(t, "spiffe://levee/tenant/acme/service/opsmesh")
	req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}} // no verified chain
	_, present, err = mtlsIdentityFromRequest(req, "levee")
	assert.True(t, present)
	assert.ErrorContains(t, err, "not verified")

	req.TLS.VerifiedChains = [][]*x509.Certificate{{leaf}}
	id, present, err := mtlsIdentityFromRequest(req, "levee")
	require.NoError(t, err)
	assert.True(t, present)
	assert.Equal(t, "acme", id.Tenant)
}

func TestAIProposalServiceIdentityAcceptsOnlyStaticOrMTLS(t *testing.T) {
	withSource := func(source string) context.Context {
		ctx := context.WithValue(context.Background(), subjectKey{}, AIProposalServiceSubject)
		return context.WithValue(ctx, credentialSourceKey{}, source)
	}
	assert.True(t, aiProposalServiceIdentity(withSource(credentialSourceStatic)))
	assert.True(t, aiProposalServiceIdentity(withSource(credentialSourceMTLS)))
	assert.False(t, aiProposalServiceIdentity(withSource(credentialSourceOIDC)))
	assert.False(t, aiProposalServiceIdentity(withSource(credentialSourceSession)))
}

// The intake middleware must accept a verified certificate identity without a
// bearer token, and must not let a presented certificate with a broken claim
// fall through to the bearer/demo paths.
func TestGatewayAuthMiddlewareMTLSIntake(t *testing.T) {
	leaf := certWithURIs(t, "spiffe://levee/tenant/acme/service/opsmesh")
	called := false
	var gotSubject, gotTenant string
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		gotSubject = SubjectFromContext(r.Context())
		gotTenant, _ = tenant.TenantFromContext(r.Context())
	})
	gw := &Gateway{cfg: ServeGatewayConfig{MTLSTrustDomain: "levee"}}
	mw := gw.authMiddleware(h)

	req := httptest.NewRequest(http.MethodPost, "/ai-change/proposals", nil)
	req.TLS = &tls.ConnectionState{
		PeerCertificates: []*x509.Certificate{leaf},
		VerifiedChains:   [][]*x509.Certificate{{leaf}},
	}
	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, req)
	assert.True(t, called)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, AIProposalServiceSubject, gotSubject)
	assert.Equal(t, "acme", gotTenant)

	// A route with a second /api/v1 prefix is still the intake after the
	// router's second strip; the auth layer must canonicalize the same way or
	// the presented certificate would be ignored on that spelling.
	called = false
	req = httptest.NewRequest(http.MethodPost, "/api/v1/ai-change/proposals", nil)
	req.TLS = &tls.ConnectionState{
		PeerCertificates: []*x509.Certificate{leaf},
		VerifiedChains:   [][]*x509.Certificate{{leaf}},
	}
	rec = httptest.NewRecorder()
	mw.ServeHTTP(rec, req)
	assert.True(t, called, "double-prefixed intake must still use the certificate identity")
	assert.Equal(t, "acme", gotTenant)

	// A certificate with no claim is a credential the caller presented; it
	// must not be ignored in favour of development-mode admission.
	called = false
	bad := certWithURIs(t, "spiffe://levee/service/other")
	req = httptest.NewRequest(http.MethodPost, "/ai-change/proposals", nil)
	req.TLS = &tls.ConnectionState{
		PeerCertificates: []*x509.Certificate{bad},
		VerifiedChains:   [][]*x509.Certificate{{bad}},
	}
	rec = httptest.NewRecorder()
	mw.ServeHTTP(rec, req)
	assert.False(t, called)
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func TestGatewayAuthMiddlewareMTLSRejectsForeignTenantInSingleTenantMode(t *testing.T) {
	leaf := certWithURIs(t, "spiffe://levee/tenant/acme/service/opsmesh")
	called := false
	gw := &Gateway{cfg: ServeGatewayConfig{
		MTLSTrustDomain:   "levee",
		MTLSAllowedTenant: "default",
	}}
	mw := gw.authMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	req := httptest.NewRequest(http.MethodPost, "/ai-change/proposals", nil)
	req.TLS = &tls.ConnectionState{
		PeerCertificates: []*x509.Certificate{leaf},
		VerifiedChains:   [][]*x509.Certificate{{leaf}},
	}
	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, req)
	assert.False(t, called)
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

// Non-intake paths keep their bearer/demo model even when a client happens to
// present a certificate: an unrelated mTLS client must not be knocked out of
// the normal API by the intake rule.
func TestGatewayAuthMiddlewareMTLSOnlyScopesIntake(t *testing.T) {
	called := false
	gw := &Gateway{cfg: ServeGatewayConfig{AuthTokens: []TokenIdentity{{
		Token: "service-token", Subject: "service:other", Tenant: "acme",
	}}}}
	h := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true })
	req := httptest.NewRequest(http.MethodGet, "/changes", nil)
	req.Header.Set("Authorization", "Bearer service-token")
	req.TLS = &tls.ConnectionState{
		PeerCertificates: []*x509.Certificate{certWithURIs(t, "spiffe://levee/service/other")},
		VerifiedChains:   [][]*x509.Certificate{{certWithURIs(t, "spiffe://levee/service/other")}},
	}
	gw.authMiddleware(h).ServeHTTP(httptest.NewRecorder(), req)
	assert.True(t, called)
}

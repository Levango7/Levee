package grpc

// mtls_identity.go turns a verified client certificate into the AI-proposal
// service identity. The certificate is the credential; the URI SAN is the
// claim. No request header selects the tenant: the tenant comes from the
// certificate the configured CA signed.
//
// Claim shape (one URI SAN):
//
//	spiffe://<trust-domain>/tenant/<tenant-id>/service/opsmesh
//
// The trust domain is not security-relevant: the CA chain already proves who
// signed the certificate. The path is: it names the service and tenant that
// the operator provisioned. A certificate with zero or multiple such claims is
// refused rather than guessed.

import (
	"crypto/x509"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

const mtlsIntakeService = "opsmesh"

// Tenant ids are used as store keys and labels. Keep the claim grammar
// deliberately small so a certificate cannot name an id the rest of the
// system would normalize differently.
var mtlsTenantPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9_-]{0,62}[a-z0-9])?$`)

// mtlsIdentityFromRequest returns present=true whenever the TLS handshake
// carried a client certificate. A present certificate whose claim is missing
// or ambiguous is an error, not a fall-through to bearer auth: silently
// ignoring a credential the caller presented is how a mis-issued certificate
// becomes a bearer-token deployment.
func mtlsIdentityFromRequest(r *http.Request) (ResolvedIdentity, bool, error) {
	if r == nil || r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return ResolvedIdentity{}, false, nil
	}
	if len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
		return ResolvedIdentity{}, true, fmt.Errorf("client certificate was not verified against the configured CA")
	}
	id, err := identityFromServiceCertificate(r.TLS.PeerCertificates[0])
	if err != nil {
		return ResolvedIdentity{}, true, err
	}
	return id, true, nil
}

func identityFromServiceCertificate(cert *x509.Certificate) (ResolvedIdentity, error) {
	if cert == nil {
		return ResolvedIdentity{}, fmt.Errorf("client certificate is missing")
	}
	tenants := map[string]struct{}{}
	sawTenantClaim := false
	for _, uri := range cert.URIs {
		if uri == nil || !strings.EqualFold(uri.Scheme, "spiffe") {
			continue
		}
		segments := strings.Split(strings.Trim(uri.Path, "/"), "/")
		if len(segments) == 0 || segments[0] != "tenant" {
			continue
		}
		sawTenantClaim = true
		if len(segments) != 4 || segments[2] != "service" || segments[3] != mtlsIntakeService {
			return ResolvedIdentity{}, fmt.Errorf("client certificate tenant URI SAN %q must be /tenant/<id>/service/%s", uri.Path, mtlsIntakeService)
		}
		tenantID := segments[1]
		if !mtlsTenantPattern.MatchString(tenantID) {
			return ResolvedIdentity{}, fmt.Errorf("client certificate tenant id %q is not a valid tenant id", tenantID)
		}
		tenants[tenantID] = struct{}{}
	}
	if !sawTenantClaim {
		return ResolvedIdentity{}, fmt.Errorf("client certificate has no /tenant/<id>/service/%s URI SAN", mtlsIntakeService)
	}
	if len(tenants) != 1 {
		return ResolvedIdentity{}, fmt.Errorf("client certificate names %d tenants; exactly one is required", len(tenants))
	}
	var tenantID string
	for id := range tenants {
		tenantID = id
	}
	return ResolvedIdentity{
		Subject: AIProposalServiceSubject,
		Tenant:  tenantID,
		Source:  credentialSourceMTLS,
	}, nil
}

// isAIProposalIntakePath is the only surface the mTLS service identity may
// call, matching the scope already enforced for the static service token.
func isAIProposalIntakePath(path string) bool {
	return path == "/ai-change/proposals" || strings.HasPrefix(path, "/ai-change/proposals/")
}

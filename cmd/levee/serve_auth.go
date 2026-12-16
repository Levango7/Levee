package main

// serve_auth.go holds serve-command authentication assembly: token
// resolution, the OIDC/GitHub verifier builders and tenant credential
// validation for named tokens. Split from cmd_serve.go.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/nexus/levee/internal/auth"
	"github.com/nexus/levee/internal/config"
	"github.com/nexus/levee/internal/grpc"
	"github.com/nexus/levee/internal/log"
)

// resolveServeToken returns the bearer token from --token or the
// LEVEE_TOKEN environment variable (flag wins).
func resolveServeToken() string {
	if serveOptToken != "" {
		return serveOptToken
	}
	return os.Getenv("LEVEE_TOKEN")
}

// serveAuth bundles the credential sources resolved before the daemon
// starts. Bundling them (rather than leaving six locals in runServe) is
// what let the safety gate move out of a function that was already at its
// complexity budget — one call, one error, no branches left behind.
type serveAuth struct {
	oidc     *auth.Verifier
	github   *auth.GitHubAuthorizer
	sessions *auth.SessionManager
}

// resolveServeAuth builds every credential source and applies the safety
// gate: a start with no credential at all is refused unless the caller
// explicitly opted in via --insecure, so an unauthenticated daemon cannot
// reach production by accident.
//
// OIDC discovery is fetched eagerly with a short timeout so a misconfigured
// issuer fails the start (fail-fast) instead of leaving a daemon that
// accepts no JWTs and cannot explain why. A GitHub session manager with an
// empty session_secret keys tokens per-process — fine for a single node,
// not for a cluster, and said out loud when it happens.
func resolveServeAuth(ctx context.Context, cfg *config.Config, token string, namedTokens []grpc.TokenIdentity) (*serveAuth, error) {
	oidcVerifier, err := buildOIDCVerifier(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("oidc: %w", err)
	}
	if oidcVerifier.Enabled() {
		log.Info("oidc authentication enabled", "issuer", cfg.Auth.OIDC.IssuerURL)
	}

	githubAuth, sessionMgr, err := buildGitHubAuth(cfg)
	if err != nil {
		return nil, fmt.Errorf("github auth: %w", err)
	}
	if githubAuth.Enabled() {
		if sessionMgr != nil && sessionMgr.Ephemeral() {
			log.Warn("github sso enabled with an ephemeral session key: sessions die on restart and do not work across nodes; set auth.github.session_secret for multi-node deployments")
		}
		log.Info("github authentication enabled", "org", cfg.Auth.GitHub.Org)
	}

	// Safety gate: refuse to start with authentication disabled unless the
	// caller explicitly opted in via --insecure. This prevents an
	// unauthenticated daemon from reaching production by accident.
	if token == "" && len(namedTokens) == 0 && !oidcVerifier.Enabled() &&
		!githubAuth.Enabled() && !serveOptInsecure {
		return nil, errors.New("refusing to start without --token (or LEVEE_TOKEN / --auth-token / auth.oidc.enabled / auth.github.enabled): all API requests would be unauthenticated. " +
			"Pass --token <secret> for production, or --insecure to accept the risk for local development")
	}
	return &serveAuth{oidc: oidcVerifier, github: githubAuth, sessions: sessionMgr}, nil
}

// validateTenantCredentials refuses to start a deployment that enabled
// multi-tenancy but bound no tenant to any credential.
//
// The failure this prevents is specific and bad: with isolation ON and every
// credential unbound, the resolver rejects every request (it fails closed, so
// nothing leaks) — but an operator who "turned on tenants" and then quietly
// changed nothing else gets a server that serves nobody, with the cause buried
// in per-request logs. Failing at startup with a precise message turns that
// into an obvious misconfiguration.
//
// It also names the two things that must be set, because the tenant has to
// come from the credential and there is no safe default to fall back to.
func validateTenantCredentials(named []grpc.TokenIdentity, verifier *auth.Verifier) error {
	for _, t := range named {
		if t.Tenant != "" {
			return nil
		}
	}
	if verifier != nil && verifier.Enabled() {
		log.Warn("OIDC is enabled and multi-tenancy is on; set auth.oidc.tenant_claim " +
			"so the tenant is read from the verified token")
		return nil
	}
	return errors.New(
		"tenant.enabled is true but no credential is bound to a tenant: " +
			"give at least one --auth-token name=secret,tenant, " +
			"or set auth.oidc.tenant_claim when OIDC is the identity source. " +
			"Refusing to start: with isolation on and no tenant bound, every request would be rejected")
}

// parseNamedTokens converts --auth-token name=secret pairs into
// grpc.TokenIdentity values. Malformed entries (missing '=' or an empty
// name/secret) are rejected so a typo cannot silently drop an identity.
//
// The optional third field binds the token to a tenant:
//
//	--auth-token alice=s3cret,acme
//
// The tenant is part of the CREDENTIAL, not a request field, so a holder of
// this token cannot act for any other tenant by changing what it sends. It
// may be omitted for a single-tenant deployment; when multi-tenancy is on, a
// token without a tenant is refused at request time rather than defaulted.
func parseNamedTokens(pairs []string) ([]grpc.TokenIdentity, error) {
	out := make([]grpc.TokenIdentity, 0, len(pairs))
	for _, p := range pairs {
		parts := strings.Split(p, ",")
		name, secret, ok := strings.Cut(strings.TrimSpace(parts[0]), "=")
		name = strings.TrimSpace(name)
		if !ok || name == "" || secret == "" {
			return nil, fmt.Errorf("--auth-token expects name=secret[,tenant], got %q", p)
		}
		id := grpc.TokenIdentity{Token: secret, Subject: name}
		if len(parts) > 1 {
			id.Tenant = strings.TrimSpace(parts[1])
		}
		if len(parts) > 2 {
			return nil, fmt.Errorf("--auth-token %q has more than the optional tenant field", name)
		}
		out = append(out, id)
	}
	return out, nil
}

// buildOIDCVerifier converts the auth.oidc config section into an
// auth.Verifier, performing IdP discovery. It returns (nil, nil) when OIDC
// is disabled. Discovery runs under a 10s timeout so a hanging IdP cannot
// stall startup indefinitely.
func buildOIDCVerifier(ctx context.Context, cfg *config.Config) (*auth.Verifier, error) {
	oc := cfg.Auth.OIDC
	if !oc.Enabled {
		return nil, nil
	}
	acfg := auth.OIDCConfig{
		Enabled:       true,
		IssuerURL:     oc.IssuerURL,
		ClientID:      oc.ClientID,
		Audience:      oc.Audience,
		UsernameClaim: oc.UsernameClaim,
		RoleClaim:     oc.RoleClaim,
		TenantClaim:   oc.TenantClaim,
		RoleMap:       oc.RoleMap,
	}
	vctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return auth.NewVerifier(vctx, acfg)
}

// buildGitHubAuth converts the auth.github config section into the OAuth
// authorizer plus the session manager for SSO-minted tokens. Both are nil
// when GitHub login is disabled. The session manager is shared by both SSO
// providers (only GitHub exists today) so all browser logins verify under
// one key.
func buildGitHubAuth(cfg *config.Config) (*auth.GitHubAuthorizer, *auth.SessionManager, error) {
	if !cfg.Auth.GitHub.Enabled {
		return nil, nil, nil
	}
	gh, err := auth.NewGitHubAuthorizer(auth.GitHubConfig{
		Enabled:      true,
		ClientID:     cfg.Auth.GitHub.ClientID,
		ClientSecret: cfg.Auth.GitHub.ClientSecret,
		Org:          cfg.Auth.GitHub.Org,
		TeamRoleMap:  cfg.Auth.GitHub.TeamRoleMap,
	})
	if err != nil {
		return nil, nil, err
	}
	// The session manager keys browser session tokens. When GitHub is the
	// only SSO provider it is only needed once it is enabled; a configured
	// secret is validated eagerly so a too-short value fails startup.
	sessions, err := auth.NewSessionManager(cfg.Auth.GitHub.SessionSecret)
	if err != nil {
		return nil, nil, err
	}
	return gh, sessions, nil
}

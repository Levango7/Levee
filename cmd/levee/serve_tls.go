package main

// serve_tls.go holds the serving-boundary TLS assembly: the gRPC listener
// certificate loading, the REST gateway TLS derivation and the mTLS tenancy
// narrowing. Split from cmd_serve.go so the serving shell stays readable.

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/nexus/levee/internal/cluster"
	"github.com/nexus/levee/internal/grpc"
	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/state"
)

// newServeGateway builds the REST gateway and attaches the in-process
// services plus the tenant-scoped store.
//
// The store passed here MUST be the same tenant-wrapped store the services
// were built with. The gateway performs its own store reads (ad-hoc gate
// verification, system views); handing it the raw store would leave those
// paths unisolated while the service methods beside them were isolated, which
// is the kind of half-covered boundary that is impossible to spot in review.
//
// clusterMgr is taken as an argument rather than read off the config by the
// caller because the gateway's announcement of coordination has to be derived
// from the same value that drives the takeover and dispatch loops below. As a
// config field set at the call site it was a literal somebody could leave at
// its zero value while the loops ran; nil-ness of the manager is the one
// statement both halves agree on, so it is computed here and checked by
// TestNewServeGatewayAnnouncesCoordinationFromTheManager.
func newServeGateway(gwCfg grpc.ServeGatewayConfig, svcStore state.Store, gateSvc *grpc.GateService,
	clusterMgr *cluster.ClusterManager) *grpc.Gateway {
	gwCfg.ClusterEnabled = clusterMgr != nil
	gw := grpc.NewGateway(gwCfg)
	// SetServices/SetMobileApproval/SetConversationEngine are attached by the
	// caller immediately after this returns, because they need locals that
	// are assembled step by step; the store is attached here so it cannot be
	// forgotten.
	gw.SetStore(svcStore)
	// Ad-hoc gate verification (POST /gates/verify). Only wired when the
	// execution engine is present: without it there is no honest way to dial
	// targets, and the endpoint answers 404 instead of failing closed.
	if gateSvc != nil {
		gw.SetGateService(gateSvc)
		log.Info("ad-hoc gate verification enabled (POST /gates/verify)")
	}
	return gw
}

// loadTLSConfig reads the cert/key pair and returns a *tls.Config suitable for
// grpc.WithTLS. When both paths are empty it returns (nil, nil) to keep the
// server in plaintext mode. Supplying only one of the two is an error.
func loadTLSConfig(certPath, keyPath string) (*tls.Config, error) {
	if certPath == "" && keyPath == "" {
		return nil, nil
	}
	if certPath == "" || keyPath == "" {
		return nil, errors.New("tls-cert and tls-key must both be supplied together")
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("load x509 key pair: %w", err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("parse server certificate: %w", err)
	}
	cert.Leaf = leaf
	now := time.Now().UTC()
	if !leaf.NotAfter.After(now) {
		return nil, fmt.Errorf("server TLS certificate expired at %s", leaf.NotAfter.UTC().Format(time.RFC3339))
	}
	if leaf.NotAfter.Before(now.Add(30 * 24 * time.Hour)) {
		log.Warn("server TLS certificate expires within 30 days",
			"not_after", leaf.NotAfter.UTC().Format(time.RFC3339),
			"days_left", int(leaf.NotAfter.Sub(now).Hours()/24))
	}
	// MinVersion pins TLS 1.2 explicitly: Go servers default to 1.2 today,
	// but the zero value is a moving floor — state it so an upgrade cannot
	// silently widen the accepted range. gatewayTLSConfig already pins the
	// gateway side; this aligns the gRPC listener.
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, nil
}

// gatewayTLSConfig enables HTTPS on the REST gateway when --http-client-ca is
// set. The gateway uses the same server certificate as the gRPC listener but
// requests (and verifies, when presented) a client certificate against the
// supplied CA. VerifyClientCertIfGiven is deliberate: the browser UI has no
// client certificate and must keep working, while the AI-proposal intake can
// present one and be authenticated by its claim.
func gatewayTLSConfig(base *tls.Config, clientCAFile string) (*tls.Config, error) {
	if strings.TrimSpace(clientCAFile) == "" {
		return nil, nil
	}
	if base == nil {
		return nil, errors.New("--http-client-ca requires --tls-cert and --tls-key")
	}
	pemBytes, err := os.ReadFile(clientCAFile)
	if err != nil {
		return nil, fmt.Errorf("read http client CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("http client CA %q contains no certificates", clientCAFile)
	}
	cfg := base.Clone()
	cfg.ClientCAs = pool
	cfg.ClientAuth = tls.VerifyClientCertIfGiven
	cfg.MinVersion = tls.VersionTLS12
	return cfg, nil
}

// buildServeGatewayTLS derives the REST gateway TLS config from the server
// certificate and optional client CA, and enforces the mTLS option invariants.
// A nil config means the gateway stays plaintext (and says why when the server
// certificate exists but no client CA does).
func buildServeGatewayTLS(base *tls.Config, clientCAFile, trustDomain string, insecure bool) (*tls.Config, error) {
	gwTLSCfg, err := gatewayTLSConfig(base, clientCAFile)
	if err != nil {
		return nil, err
	}
	if clientCAFile != "" && strings.TrimSpace(trustDomain) == "" {
		return nil, errors.New("--http-client-ca requires a non-empty --http-client-trust-domain")
	}
	if base != nil && gwTLSCfg == nil {
		log.Warn("REST gateway is plaintext although --tls-cert/--tls-key are set; pass --http-client-ca to serve HTTPS on --http-addr, or terminate TLS at a sidecar")
	}
	if gwTLSCfg != nil && insecure {
		log.Warn("mTLS certificate-only lab: --insecure leaves every non-intake REST endpoint unauthenticated; use it only on an isolated host")
	}
	return gwTLSCfg, nil
}

// serveMTLSAllowedTenant narrows certificate claims to the default tenant when
// tenancy is disabled: the rest of the process keys everything to that tenant,
// so a certificate naming another tenant would address state no request shares.
func serveMTLSAllowedTenant(gwTLSCfg *tls.Config, tenancyEnabled bool) string {
	if gwTLSCfg != nil && !tenancyEnabled {
		return state.DefaultTenantID
	}
	return ""
}

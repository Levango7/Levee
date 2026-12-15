// engine_cli.go wires the execution engine (internal/wiring, the same
// assembly factory serve uses) into local CLI commands. Both files here
// reuse serve's credential-resolver type so the CLI and the server expand
// LEVEE_MASTER_PASSWORD-backed credentials identically.

package main

import (
	"context"
	"fmt"
	"os"

	"github.com/nexus/levee/internal/approval"
	sshchannel "github.com/nexus/levee/internal/channel/ssh"
	"github.com/nexus/levee/internal/credential"
	"github.com/nexus/levee/internal/grpc"
	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/wiring"
)

// cliCredentialResolver expands LEVEE_MASTER_PASSWORD into the encrypted
// credential resolver. It returns nil (no error) when the password is
// unset or the store cannot be opened: channels then dial targets
// unauthenticated — the exact convention serve logs as a warning.
func cliCredentialResolver(store state.Store) wiring.CredentialResolver {
	mp := os.Getenv("LEVEE_MASTER_PASSWORD")
	if mp == "" {
		return nil
	}
	cs, err := credential.NewCredentialStore(store, mp)
	if err != nil {
		return nil
	}
	return &serveCredentialResolver{store: cs}
}

// cliChangeServiceFactory builds the ChangeService the CLI's engine-backed
// commands use (apply, rollback). It is a variable rather than a direct call
// so a test can substitute a service wired to a stub engine: these commands
// end up executing on hosts, and a command that can only be exercised against
// a real host is a command nobody tests. Production always uses
// newCLIChangeService.
var cliChangeServiceFactory = newCLIChangeService

// cliEngineFactory keeps option application observable to assembly tests;
// production always uses wiring.NewEngine.
var cliEngineFactory = wiring.NewEngine

// newCLIChangeService builds the in-process ChangeService with a real
// engine adapter attached: PlanChange persists plan artifacts and
// ApplyChange executes them through the closure machinery. The approval
// service rides the same store so `levee plan` kicks off the approval
// chain (risk-tiered routing) exactly like serve does — otherwise the
// CLI would produce plans whose pending approvals never exist and
// `levee approve` would find nothing to decide on. Command code must
// inject the actor via grpc.ContextWithActor so audits attribute to the
// CLI user rather than the "grpc-user" fallback.
func newCLIChangeService(store state.Store) (*grpc.ChangeService, error) {
	opts := []wiring.Option{wiring.WithCredentialResolver(cliCredentialResolver(store))}
	// CLI `apply --engine-enabled` uses this same assembly as serve. The
	// snapshot strategy is fail-closed without a store, so let the lab/pilot
	// path name it explicitly instead of silently refusing every such plan.
	// This mirrors serve's --engine-snapshot-dir flag (which is not a flag on
	// `levee apply` today).
	if snapshotDir := os.Getenv("LEVEE_ENGINE_SNAPSHOT_DIR"); snapshotDir != "" {
		opts = append(opts, wiring.WithSnapshotDir(snapshotDir))
	}
	// The plan-time irreversibility gate must see the same plugin-declared
	// destructive actions serve sees, or the verdict (and the plan hash that
	// carries it) would depend on whether the plan came from the CLI or the
	// server. Loading config mirrors openStore; a present-but-unreadable
	// registry fails the command rather than judging plugin steps reversible.
	cfg, err := loadConfigForCmd()
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	pluginPolicy, policyErr := declaredPluginActionPolicy(context.Background(), cfg)
	if policyErr != nil {
		return nil, policyErr
	}
	if !pluginPolicy.IsEmpty() {
		opts = append(opts, wiring.WithPluginActionPolicy(pluginPolicy))
	}
	// Mirror serve's SSH defaults too. Without this, CLI apply silently ignores
	// channel.ssh.known_hosts / strict_host_check and every SSH target falls
	// back to the operator's global known_hosts file.
	sshchannel.SetDefaultConfig(
		cfg.Channel.SSH.StrictHostCheck,
		cfg.Channel.SSH.KnownHosts,
		cfg.Channel.SSH.BecomeMethod,
		cfg.Channel.SSH.BecomeUser,
		cfg.Channel.SSH.AuthMethod,
		cfg.Channel.SSH.Port,
		cfg.Channel.SSH.ConnectTimeout,
	)
	sshchannel.SetDefaultKeyPath(cfg.Channel.SSH.KeyPath)
	sshchannel.SetDefaultPoolSize(cfg.Channel.SSH.PoolSize)
	// Same rule as serve: the calendar gates must read the database the operator's
	// `levee calendar` commands write, and a failure to open it is reported rather
	// than turned into an inert gate.
	cal, calErr := calendarFor(context.Background(), store)
	if calErr != nil {
		log.Warn("change calendar UNAVAILABLE for this local command — freeze periods will not block plan or apply",
			"error", calErr)
	} else {
		opts = append(opts, wiring.WithChangeCalendar(cal))
	}
	engine := cliEngineFactory(store, opts...).Adapter()
	// The fourth argument is the policy authorizer, and passing nil here is what
	// made local mode the one path that skipped every judgement the server makes.
	// localAuthorizer returns nil unless --as asked otherwise, so the default
	// behaves exactly as before.
	authzSvc, err := localAuthorizer()
	if err != nil {
		return nil, err
	}
	return grpc.NewChangeService(store, engine, approval.NewService(newApprovalStoreAdapter(store)), nil).WithAuthorizer(authzSvc), nil
}

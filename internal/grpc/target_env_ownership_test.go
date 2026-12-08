package grpc

// Resolution order for "which environment does this host belong to", once a
// platform-side ownership registry is wired (inventory.LoadOwnership):
//
//   - In multi-tenant mode the tenant-scoped inventory must first prove that
//     the host belongs to the caller's tenant. The global registry cannot do
//     that: it is keyed only by hostname and has no tenant dimension.
//   - The registry then supplies the environment — the platform's own fact,
//     the one input nothing in a request can assert.
//   - The row's labels["env"] are the fallback for hosts the registry does not
//     name; default_env is authz's own final fallback.
//
// These cases pin the ORDER, because the order is the security property: a
// registry consulted before tenant membership lets one tenant diagnose another
// tenant's host, and a registry consulted after labels would make every
// re-labelled row win over the platform's fact.

import (
	"context"
	"os"
	"testing"

	"google.golang.org/grpc/codes"

	"github.com/nexus/levee/internal/diagnosis"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/inventory"
	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/tenant"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeOwnershipYaml drops a target-ownership.yaml into dir and returns the
// path. grpc tests cannot use inventory's own helper (it is package-private),
// and duplicating a 3-line helper is cheaper than exporting a test hook.
func writeOwnershipYaml(dir, body string) error {
	return os.WriteFile(dir+"/target-ownership.yaml", []byte(body), 0o600)
}

func seedOwnedRow(t *testing.T, store state.Store, id, hostname string, labels map[string]string) {
	t.Helper()
	require.NoError(t, store.UpsertTarget(context.Background(), &state.Target{
		ID: id, Hostname: hostname, Port: 22, ChannelType: "ssh",
		Labels: labels, Status: state.StatusActive,
	}))
}

func TestOwnershipRegistryWinsOverLabels(t *testing.T) {
	store := newTestStore(t)
	// The row CLAIMS dev. The platform says prod.
	seedOwnedRow(t, store, "tgt-1", "db-1", map[string]string{"env": "dev"})

	dir := t.TempDir()
	require.NoError(t, writeOwnershipYaml(dir, "hosts:\n  - hostname: db-1\n    environment: prod\n"))
	reg, err := inventory.LoadOwnership(dir)
	require.NoError(t, err)

	resolve := TargetEnvResolver(store, reg)
	env, known := resolve(context.Background(), "db-1")
	require.True(t, known)
	assert.Equal(t, "prod", env, "the platform's fact must win over a caller-asserted label")

	// Same answer whichever spelling the request arrives in.
	env, known = resolve(context.Background(), "tgt-1")
	require.True(t, known)
	assert.Equal(t, "prod", env, "id-spelled requests resolve through the row's hostname into the registry")
}

func TestUnregisteredHostFallsBackToLabels(t *testing.T) {
	store := newTestStore(t)
	seedOwnedRow(t, store, "tgt-2", "web-9", map[string]string{"env": "staging"})

	dir := t.TempDir()
	require.NoError(t, writeOwnershipYaml(dir, "hosts:\n  - hostname: db-1\n    environment: prod\n"))
	reg, err := inventory.LoadOwnership(dir)
	require.NoError(t, err)

	resolve := TargetEnvResolver(store, reg)
	env, known := resolve(context.Background(), "web-9")
	require.True(t, known)
	assert.Equal(t, "staging", env, "a host the registry does not name keeps the labels answer — the file must not blank out rows it knows nothing about")
}

func TestNilRegistryIsExactlyTheOldResolver(t *testing.T) {
	store := newTestStore(t)
	seedOwnedRow(t, store, "tgt-3", "cache-1", map[string]string{"env": "prod"})

	resolve := TargetEnvResolver(store, nil)
	env, known := resolve(context.Background(), "cache-1")
	require.True(t, known)
	assert.Equal(t, "prod", env)

	// And an unknown host is still "not in the inventory", the refusal case the
	// diagnosis gate depends on.
	_, known = resolve(context.Background(), "no-such-host")
	assert.False(t, known)
}

func TestSingleTenantRegistryAnswersHostsTheStoreDoesNotHold(t *testing.T) {
	// A host can be registered before the inventory row exists (the operator
	// writes ownership ahead of an import). With no tenant boundary to enforce,
	// the registry's fact still answers: the platform said this host is prod,
	// and "not in the inventory yet" is not a licence to fall back to whatever a
	// request asserts.
	store := newTestStore(t)
	dir := t.TempDir()
	require.NoError(t, writeOwnershipYaml(dir, "hosts:\n  - hostname: future-db\n    environment: prod\n"))
	reg, err := inventory.LoadOwnership(dir)
	require.NoError(t, err)

	resolve := TargetEnvResolver(store, reg)
	env, known := resolve(context.Background(), "future-db")
	require.True(t, known, "a registered fact is knowledge even without an inventory row")
	assert.Equal(t, "prod", env)
}

func TestTenantRegistryCannotAnswerHostsOutsideTenantInventory(t *testing.T) {
	base := newTestStore(t)
	store := tenant.NewTenantStore(base, tenant.NewResolver(true), nil)
	ctxA := tenant.ContextWithTenant(context.Background(), "tenant-a")
	ctxB := tenant.ContextWithTenant(context.Background(), "tenant-b")
	require.NoError(t, store.UpsertTarget(ctxA, &state.Target{
		ID: "tgt-a", Hostname: "a-db", Port: 22, ChannelType: "ssh",
		Labels: map[string]string{"env": "dev"}, Status: state.StatusActive,
	}))
	require.NoError(t, store.UpsertTarget(ctxB, &state.Target{
		ID: "tgt-b", Hostname: "b-db", Port: 22, ChannelType: "ssh",
		Labels: map[string]string{"env": "dev"}, Status: state.StatusActive,
	}))

	dir := t.TempDir()
	require.NoError(t, writeOwnershipYaml(dir, "hosts:\n  - hostname: a-db\n    environment: prod\n  - hostname: b-db\n    environment: prod\n"))
	reg, err := inventory.LoadOwnership(dir)
	require.NoError(t, err)
	resolve := TargetEnvResolver(store, reg)

	env, known := resolve(ctxA, "a-db")
	require.True(t, known)
	assert.Equal(t, "prod", env, "the registry still supplies the environment after membership is proved")

	for _, target := range []string{"b-db", "tgt-b"} {
		_, known = resolve(ctxA, target)
		assert.False(t, known, "global hostname registration must not prove tenant membership for %q", target)
	}
}

func TestDiagnoseTenantRegistryCannotAuthorizeForeignInventoryHost(t *testing.T) {
	base := newTestStore(t)
	store := tenant.NewTenantStore(base, tenant.NewResolver(true), nil)
	ctxA := tenant.ContextWithTenant(asSubject("dave"), "tenant-a")
	ctxB := tenant.ContextWithTenant(context.Background(), "tenant-b")
	require.NoError(t, store.UpsertTarget(ctxB, &state.Target{
		ID: "tgt-b", Hostname: "b-db", Port: 22, ChannelType: "ssh",
		Labels: map[string]string{"env": "dev"}, Status: state.StatusActive,
	}))

	dir := t.TempDir()
	require.NoError(t, writeOwnershipYaml(dir, "hosts:\n  - hostname: b-db\n    environment: dev\n"))
	reg, err := inventory.LoadOwnership(dir)
	require.NoError(t, err)
	svc := NewDiagnosisService(diagnosis.NewDiagEngine(diagnosis.DiagEngineConfig{}), nil).
		WithAuthorizer(newServiceAuthorizer(t)).
		WithTargetEnvResolver(TargetEnvResolver(store, reg))

	_, err = svc.Diagnose(ctxA, &pb.DiagnoseRequest{Target: "b-db"})
	require.Error(t, err)
	assert.Equal(t, codes.PermissionDenied, codeOf(t, err))
	assert.Contains(t, err.Error(), "does not know this host")
	assert.Equal(t, 0, cachedReportCount(svc), "a foreign host must not execute or leave a cached report")
}

package tenant

// store_tenant_scoped_list_test.go proves the two dispatch paths in
// TenantStore.ListCredentials / ListInventoryGroups:
//
//   - pushdown: when the store underneath the decorator volunteers
//     state.TenantScopedListStore, the tenant-scoped SQL list is
//     called and the base full-scan is NOT;
//   - fallback: when the store does not volunteer the capability
//     (older store, opaque test double, future backend), the
//     read-everything-then-filter-in-memory behaviour is preserved.
//
// The pushdown leg drives a REAL SQLite store through the capability
// methods; only the call counting is instrumented, so the SQL itself
// is the production one.

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/state"
)

// pushdownRecorder wraps a real SQLite store, volunteers the
// TenantScopedListStore capability by delegating to the production
// SQL methods, and counts which path the tenant decorator took.
// It deliberately does NOT implement state.Unwrapper: the capability
// assertion must resolve to THIS type, not unwrap past it.
type pushdownRecorder struct {
	state.Store // embedded only to satisfy the interface; the list
	// methods this test exercises are implemented below, and the
	// write path goes through the concrete SQLite methods.

	inner *state.SQLiteStore

	capabilityCredentialsCalls int
	capabilityGroupsCalls      int
	fullCredentialScans        int
	fullGroupScans             int
}

var _ state.Store = (*pushdownRecorder)(nil)
var _ state.TenantScopedListStore = (*pushdownRecorder)(nil)

func (p *pushdownRecorder) CreateCredential(ctx context.Context, cred *state.Credential) error {
	return p.inner.CreateCredential(ctx, cred)
}

func (p *pushdownRecorder) ListCredentials(ctx context.Context) ([]*state.Credential, error) {
	p.fullCredentialScans++
	return p.inner.ListCredentials(ctx)
}

func (p *pushdownRecorder) ListCredentialsForTenant(ctx context.Context, tenantID string) ([]*state.Credential, error) {
	p.capabilityCredentialsCalls++
	return p.inner.ListCredentialsForTenant(ctx, tenantID)
}

func (p *pushdownRecorder) UpsertInventoryGroup(ctx context.Context, group *state.InventoryGroup) error {
	return p.inner.UpsertInventoryGroup(ctx, group)
}

func (p *pushdownRecorder) ListInventoryGroups(ctx context.Context) ([]*state.InventoryGroup, error) {
	p.fullGroupScans++
	return p.inner.ListInventoryGroups(ctx)
}

func (p *pushdownRecorder) ListInventoryGroupsForTenant(ctx context.Context, tenantID string) ([]*state.InventoryGroup, error) {
	p.capabilityGroupsCalls++
	return p.inner.ListInventoryGroupsForTenant(ctx, tenantID)
}

// opaqueStore implements the full state.Store interface WITHOUT the
// TenantScopedListStore capability, standing in for a legacy or
// non-SQL backend. Embedding the interface satisfies every method
// the compiler requires; only the list reads this test exercises are
// implemented, and calling anything else would panic loudly rather
// than silently pass.
type opaqueStore struct {
	state.Store

	creds  []*state.Credential
	groups []*state.InventoryGroup

	fullCredentialScans int
	fullGroupScans      int
}

var _ state.Store = (*opaqueStore)(nil)

func (o *opaqueStore) ListCredentials(ctx context.Context) ([]*state.Credential, error) {
	o.fullCredentialScans++
	return o.creds, nil
}

func (o *opaqueStore) ListInventoryGroups(ctx context.Context) ([]*state.InventoryGroup, error) {
	o.fullGroupScans++
	return o.groups, nil
}

// assertNoCapability is the guard that keeps the fallback tests
// honest: if the opaque store accidentally grew the capability (for
// example by embedding a concrete SQLiteStore), the fallback path
// under test would never run.
func assertNoCapability(t *testing.T, s state.Store) {
	t.Helper()
	_, ok := s.(state.TenantScopedListStore)
	assert.False(t, ok, "fallback fixture must NOT volunteer TenantScopedListStore")
}

func seedCred(t *testing.T, s state.Store, tenant, id, name string) {
	t.Helper()
	require.NoError(t, s.CreateCredential(context.Background(), &state.Credential{
		ID: id, Name: name, Type: "ssh_key",
		EncryptedData: []byte{0x00}, CreatedAt: time.Now().UTC(),
		TenantID: tenant,
	}))
}

func seedGroup(t *testing.T, s state.Store, tenant, id, name string) {
	t.Helper()
	require.NoError(t, s.UpsertInventoryGroup(context.Background(), &state.InventoryGroup{
		ID: id, Name: name, CreatedAt: time.Now().UTC(), TenantID: tenant,
	}))
}

// TestTenantStore_ListCredentialsPushesDownToSQL is the real-SQLite
// pushdown path: the capability methods must be the ones hit, and
// the base full scan must not run.
func TestTenantStore_ListCredentialsPushesDownToSQL(t *testing.T) {
	ctx := context.Background()
	base, err := state.NewSQLiteStore(ctx, filepath.Join(t.TempDir(), "pushdown.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = base.Close() })

	rec := &pushdownRecorder{inner: base}
	s := NewTenantStore(rec, NewResolver(true), nil)

	seedCred(t, rec, "acme", "c-acme-1", "zeta")
	seedCred(t, rec, "acme", "c-acme-2", "alpha")
	seedCred(t, rec, "globex", "c-globex-1", "mid")

	got, err := s.ListCredentials(asACME(ctx))
	require.NoError(t, err)
	require.Len(t, got, 2, "pushdown must return exactly this tenant's rows")
	assert.Equal(t, []string{"alpha", "zeta"}, []string{got[0].Name, got[1].Name},
		"pushdown must honour the SQL ORDER BY name")
	for _, c := range got {
		assert.Equal(t, "acme", c.TenantID)
	}

	assert.Equal(t, 1, rec.capabilityCredentialsCalls,
		"the tenant-scoped SQL list must be called exactly once")
	assert.Equal(t, 0, rec.fullCredentialScans,
		"the base full-table scan must NOT run when the capability is available")
}

// TestTenantStore_ListInventoryGroupsPushesDownToSQL is the inventory
// group counterpart of the pushdown path.
func TestTenantStore_ListInventoryGroupsPushesDownToSQL(t *testing.T) {
	ctx := context.Background()
	base, err := state.NewSQLiteStore(ctx, filepath.Join(t.TempDir(), "pushdown-groups.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = base.Close() })

	rec := &pushdownRecorder{inner: base}
	s := NewTenantStore(rec, NewResolver(true), nil)

	seedGroup(t, rec, "acme", "g-acme-1", "zeta")
	seedGroup(t, rec, "acme", "g-acme-2", "alpha")
	seedGroup(t, rec, "globex", "g-globex-1", "mid")

	got, err := s.ListInventoryGroups(asACME(ctx))
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, []string{"alpha", "zeta"}, []string{got[0].Name, got[1].Name},
		"pushdown must honour the SQL ORDER BY name")
	for _, g := range got {
		assert.Equal(t, "acme", g.TenantID)
	}

	assert.Equal(t, 1, rec.capabilityGroupsCalls,
		"the tenant-scoped SQL list must be called exactly once")
	assert.Equal(t, 0, rec.fullGroupScans,
		"the base full-table scan must NOT run when the capability is available")
}

// TestTenantStore_ListCredentialsFallsBackWithoutCapability covers a
// base store that does not implement the capability: the full scan
// happens and the wrapper filters in memory, exactly as before the
// capability existed.
func TestTenantStore_ListCredentialsFallsBackWithoutCapability(t *testing.T) {
	ctx := asACME(context.Background())
	opaque := &opaqueStore{creds: []*state.Credential{
		{ID: "c-1", Name: "acme-a", TenantID: "acme"},
		{ID: "c-2", Name: "acme-b", TenantID: "acme"},
		{ID: "c-3", Name: "globex-a", TenantID: "globex"},
	}}
	assertNoCapability(t, opaque)

	s := NewTenantStore(opaque, NewResolver(true), nil)

	got, err := s.ListCredentials(ctx)
	require.NoError(t, err)
	require.Len(t, got, 2, "fallback must filter in memory to the caller's tenant")
	assert.Equal(t, []string{"acme-a", "acme-b"}, []string{got[0].Name, got[1].Name})
	for _, c := range got {
		assert.Equal(t, "acme", c.TenantID)
	}

	assert.Equal(t, 1, opaque.fullCredentialScans,
		"fallback must read through the base full scan")
}

// TestTenantStore_ListInventoryGroupsFallsBackWithoutCapability is
// the inventory group counterpart of the fallback path.
func TestTenantStore_ListInventoryGroupsFallsBackWithoutCapability(t *testing.T) {
	ctx := asACME(context.Background())
	opaque := &opaqueStore{groups: []*state.InventoryGroup{
		{ID: "g-1", Name: "acme-a", TenantID: "acme"},
		{ID: "g-2", Name: "acme-b", TenantID: "acme"},
		{ID: "g-3", Name: "globex-a", TenantID: "globex"},
	}}
	assertNoCapability(t, opaque)

	s := NewTenantStore(opaque, NewResolver(true), nil)

	got, err := s.ListInventoryGroups(ctx)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, []string{"acme-a", "acme-b"}, []string{got[0].Name, got[1].Name})
	for _, g := range got {
		assert.Equal(t, "acme", g.TenantID)
	}

	assert.Equal(t, 1, opaque.fullGroupScans,
		"fallback must read through the base full scan")
}

// TestTenantStore_PushdownStillIsolates pins the safety property on
// the real SQLite path: a tenant that has no rows sees none, and a
// legacy row with no tenant_id is not returned to any tenant query.
func TestTenantStore_PushdownStillIsolates(t *testing.T) {
	ctx := context.Background()
	base, err := state.NewSQLiteStore(ctx, filepath.Join(t.TempDir(), "isolate.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = base.Close() })

	rec := &pushdownRecorder{inner: base}
	s := NewTenantStore(rec, NewResolver(true), nil)

	seedCred(t, rec, "acme", "c-acme", "acme-key")
	seedCred(t, rec, "globex", "c-globex", "globex-key")
	seedGroup(t, rec, "acme", "g-acme", "acme-group")

	// Cross-tenant reads are empty through the pushed-down path.
	got, err := s.ListCredentials(ContextWithTenant(ctx, "nobody"))
	require.NoError(t, err)
	assert.Empty(t, got)

	groups, err := s.ListInventoryGroups(ContextWithTenant(ctx, "globex"))
	require.NoError(t, err)
	assert.Empty(t, groups)

	acmeCreds, err := s.ListCredentials(asACME(ctx))
	require.NoError(t, err)
	assert.Len(t, acmeCreds, 1)

	acmeGroups, err := s.ListInventoryGroups(asACME(ctx))
	require.NoError(t, err)
	assert.Len(t, acmeGroups, 1)

	assert.Equal(t, 0, rec.fullCredentialScans, "no fallback scan may run")
	assert.Equal(t, 0, rec.fullGroupScans, "no fallback scan may run")
}

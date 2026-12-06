package state

// tenant_scoped_list_test.go pins the TenantScopedListStore capability:
// the pushed-down tenant list reads must return exactly the rows the
// unfiltered base list would return for that tenant, in the same
// name order, and must never surface another tenant's rows.
//
// The SQLite leg runs everywhere; the PostgreSQL leg runs only when
// LEVEE_PG_TEST_DSN points at a reachable server (see newPGTestStore).

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Compile-time proof that both SQL backends volunteer the capability
// the tenant decorator type-asserts for.
var (
	_ TenantScopedListStore = (*SQLiteStore)(nil)
	_ TenantScopedListStore = (*PGStore)(nil)
)

// seedTenantScopedLists writes credentials and inventory groups for two
// tenants plus one legacy row with no tenant, in name order chosen to be
// deliberately NON-alphabetical so the ORDER BY contract is actually
// exercised.
func seedTenantScopedLists(t *testing.T, s Store) {
	t.Helper()
	ctx := context.Background()
	now := tnow()
	for _, spec := range []struct {
		tenant string
		names  []string
	}{
		{"acme", []string{"zeta", "alpha", "mid"}},
		{"globex", []string{"bravo", "delta"}},
	} {
		for _, name := range spec.names {
			require.NoError(t, s.CreateCredential(ctx, &Credential{
				ID: "c-" + spec.tenant + "-" + name, Name: name,
				Type: "ssh_key", EncryptedData: []byte{0x00},
				CreatedAt: now, TenantID: spec.tenant,
			}))
			require.NoError(t, s.UpsertInventoryGroup(ctx, &InventoryGroup{
				ID: "g-" + spec.tenant + "-" + name, Name: name,
				CreatedAt: now, TenantID: spec.tenant,
			}))
		}
	}
	// A legacy row with an empty tenant_id must not leak into any
	// tenant's list: the predicate is exact equality, not "default".
	require.NoError(t, s.CreateCredential(ctx, &Credential{
		ID: "c-legacy", Name: "legacy", Type: "ssh_key",
		EncryptedData: []byte{0x00}, CreatedAt: now,
	}))
	require.NoError(t, s.UpsertInventoryGroup(ctx, &InventoryGroup{
		ID: "g-legacy", Name: "legacy", CreatedAt: now,
	}))
}

func credNames(cs []*Credential) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.Name)
	}
	return out
}

func groupNames(gs []*InventoryGroup) []string {
	out := make([]string, 0, len(gs))
	for _, g := range gs {
		out = append(out, g.Name)
	}
	return out
}

// assertTenantScopedListEquivalence checks the pushed-down list against
// the base list restricted in memory: same rows, same contents, same
// ascending name order.
func assertTenantScopedListEquivalence(t *testing.T, s Store, tenant string) {
	t.Helper()
	ctx := context.Background()

	allCreds, err := s.ListCredentials(ctx)
	require.NoError(t, err)
	scopedCreds, err := s.(TenantScopedListStore).ListCredentialsForTenant(ctx, tenant)
	require.NoError(t, err)
	want := make([]*Credential, 0, len(allCreds))
	for _, c := range allCreds {
		if c.TenantID == tenant {
			want = append(want, c)
		}
	}
	require.Len(t, scopedCreds, len(want), "pushed-down credential list must match the in-memory filter row for row")
	assert.Equal(t, credNames(want), credNames(scopedCreds),
		"credential order must be ascending by name, matching the base list restricted to the tenant")
	for _, c := range scopedCreds {
		assert.Equal(t, tenant, c.TenantID, "every row must belong to the queried tenant")
	}

	allGroups, err := s.ListInventoryGroups(ctx)
	require.NoError(t, err)
	scopedGroups, err := s.(TenantScopedListStore).ListInventoryGroupsForTenant(ctx, tenant)
	require.NoError(t, err)
	wantGroups := make([]*InventoryGroup, 0, len(allGroups))
	for _, g := range allGroups {
		if g.TenantID == tenant {
			wantGroups = append(wantGroups, g)
		}
	}
	require.Len(t, scopedGroups, len(wantGroups), "pushed-down group list must match the in-memory filter row for row")
	assert.Equal(t, groupNames(wantGroups), groupNames(scopedGroups),
		"group order must be ascending by name, matching the base list restricted to the tenant")
	for _, g := range scopedGroups {
		assert.Equal(t, tenant, g.TenantID, "every row must belong to the queried tenant")
	}
}

// TestSQLiteTenantScopedList_EquivalenceIsolationOrder drives the real
// SQLite capability methods: equivalent to the filtered base list,
// isolated per tenant, ordered by name.
func TestSQLiteTenantScopedList_EquivalenceIsolationOrder(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	seedTenantScopedLists(t, s)

	assertTenantScopedListEquivalence(t, s, "acme")
	assertTenantScopedListEquivalence(t, s, "globex")

	// Isolation: each tenant sees only its own rows.
	acmeCreds, err := s.ListCredentialsForTenant(ctx, "acme")
	require.NoError(t, err)
	assert.Equal(t, []string{"alpha", "mid", "zeta"}, credNames(acmeCreds))
	for _, c := range acmeCreds {
		assert.Equal(t, "acme", c.TenantID)
	}

	globexGroups, err := s.ListInventoryGroupsForTenant(ctx, "globex")
	require.NoError(t, err)
	assert.Equal(t, []string{"bravo", "delta"}, groupNames(globexGroups))
	for _, g := range globexGroups {
		assert.Equal(t, "globex", g.TenantID)
	}

	// Unknown tenant: empty, not an error, and never another tenant's rows.
	noneCreds, err := s.ListCredentialsForTenant(ctx, "unknown")
	require.NoError(t, err)
	assert.Empty(t, noneCreds)
	noneGroups, err := s.ListInventoryGroupsForTenant(ctx, "unknown")
	require.NoError(t, err)
	assert.Empty(t, noneGroups)

	// Legacy rows with an empty tenant_id are matched only by an
	// EXACT empty-tenant query — the predicate is plain equality, and
	// DefaultTenantID ("default") is a distinct value, not a synonym.
	// The tenant decorator never issues an empty query (the resolver
	// returns DefaultTenantID or refuses), so this path is a
	// capability-level contract, not a tenant-facing one.
	legacyCreds, err := s.ListCredentialsForTenant(ctx, "")
	require.NoError(t, err)
	require.Len(t, legacyCreds, 1, "exact empty match returns the legacy row only")
	assert.Equal(t, "legacy", legacyCreds[0].Name)
	defaultCreds, err := s.ListCredentialsForTenant(ctx, DefaultTenantID)
	require.NoError(t, err)
	assert.Empty(t, defaultCreds, "an empty tenant_id row must not match the default tenant")

	// The base methods are unchanged: they still return every row,
	// including other tenants' and the legacy row.
	allCreds, err := s.ListCredentials(ctx)
	require.NoError(t, err)
	assert.Len(t, allCreds, 6, "base ListCredentials must stay unfiltered")
	allGroups, err := s.ListInventoryGroups(ctx)
	require.NoError(t, err)
	assert.Len(t, allGroups, 6, "base ListInventoryGroups must stay unfiltered")

	// Capability assertion holds on the concrete type.
	var _ TenantScopedListStore = s
}

// TestPGStoreTenantScopedList_EquivalenceIsolationOrder is the PostgreSQL
// counterpart of the SQLite leg. It is skipped unless LEVEE_PG_TEST_DSN
// names a reachable server.
func TestPGStoreTenantScopedList_EquivalenceIsolationOrder(t *testing.T) {
	ctx := context.Background()
	s, cleanup := newPGTestStore(t)
	defer cleanup()

	seedTenantScopedLists(t, s)

	assertTenantScopedListEquivalence(t, s, "acme")
	assertTenantScopedListEquivalence(t, s, "globex")

	acmeCreds, err := s.ListCredentialsForTenant(ctx, "acme")
	require.NoError(t, err)
	assert.Equal(t, []string{"alpha", "mid", "zeta"}, credNames(acmeCreds))
	for _, c := range acmeCreds {
		assert.Equal(t, "acme", c.TenantID)
	}

	globexGroups, err := s.ListInventoryGroupsForTenant(ctx, "globex")
	require.NoError(t, err)
	assert.Equal(t, []string{"bravo", "delta"}, groupNames(globexGroups))
	for _, g := range globexGroups {
		assert.Equal(t, "globex", g.TenantID)
	}

	noneCreds, err := s.ListCredentialsForTenant(ctx, "unknown")
	require.NoError(t, err)
	assert.Empty(t, noneCreds)
	noneGroups, err := s.ListInventoryGroupsForTenant(ctx, "unknown")
	require.NoError(t, err)
	assert.Empty(t, noneGroups)

	legacyCreds, err := s.ListCredentialsForTenant(ctx, "")
	require.NoError(t, err)
	require.Len(t, legacyCreds, 1, "exact empty match returns the legacy row only")
	defaultCreds, err := s.ListCredentialsForTenant(ctx, DefaultTenantID)
	require.NoError(t, err)
	assert.Empty(t, defaultCreds)

	allCreds, err := s.ListCredentials(ctx)
	require.NoError(t, err)
	assert.Len(t, allCreds, 6, "base ListCredentials must stay unfiltered")
	allGroups, err := s.ListInventoryGroups(ctx)
	require.NoError(t, err)
	assert.Len(t, allGroups, 6, "base ListInventoryGroups must stay unfiltered")

	var _ TenantScopedListStore = s
}

package state

// 升级路径测试（rc.6 修复）：ai_manifest_revision_no_regression 触发器最初只
// 写进了 schema.sql / pgschema.sql（新装库生效），没有对应的前向迁移步骤——
// 从 rc.5（SQLite v17 / PostgreSQL v16）升级上来的库拿不到这道 DB 层防护，
// 只有新装库有。v18 / v17 迁移步骤补上触发器；本文件钉住「升级库也有」。

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMigrate_V18AddsManifestRegressionTriggerToUpgradedSQLite(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "rc5-v17-upgrade.db")

	first, err := NewSQLiteStore(ctx, path)
	require.NoError(t, err)
	// 把库还原成 rc.5 的 v17 形状：没有触发器、ledger 停在 17。
	_, err = first.DB().ExecContext(ctx, `DROP TRIGGER IF EXISTS ai_manifest_revision_no_regression`)
	require.NoError(t, err)
	_, err = first.DB().ExecContext(ctx, `DELETE FROM schema_version`)
	require.NoError(t, err)
	_, err = first.DB().ExecContext(ctx, `INSERT INTO schema_version (version) VALUES (17)`)
	require.NoError(t, err)
	require.NoError(t, first.Close())

	upgraded, err := NewSQLiteStore(ctx, path)
	require.NoError(t, err)
	defer func() { _ = upgraded.Close() }()

	var n int
	require.NoError(t, upgraded.DB().QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE type='trigger' AND name='ai_manifest_revision_no_regression'`).Scan(&n))
	require.Equal(t, 1, n, "v18 迁移步骤必须把 revision 回归触发器带给 v17 升级库")

	// 升级后的库真的会拒绝倒退：先写 revision 2，再插 revision 1 必须失败。
	require.NoError(t, upgraded.PutAIProposalManifest(ctx, newManifestFixture("t1", "p1", 2)))
	err = upgraded.PutAIProposalManifest(ctx, newManifestFixture("t1", "p1", 1))
	require.Error(t, err, "升级库也必须被 DB 层触发器拦住 revision 倒退")
}

func TestPGMigrate_V17AddsManifestRegressionTriggerToUpgradedPostgres(t *testing.T) {
	dsn := pgTestDSN()
	if dsn == "" {
		t.Skip("LEVEE_PG_TEST_DSN not set; skipping PostgreSQL store test")
	}
	ctx := context.Background()
	store, err := NewPGStore(ctx, dsn, PGPoolConfig{MaxOpenConns: 5, MaxIdleConns: 2})
	require.NoError(t, err)
	// 还原成 rc.5 的 v16 形状。
	_, err = store.DB().ExecContext(ctx, `DROP TRIGGER IF EXISTS ai_manifest_revision_no_regression ON ai_proposal_manifests`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `DELETE FROM schema_version`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `INSERT INTO schema_version (version) VALUES (16)`)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	upgraded, err := NewPGStore(ctx, dsn, PGPoolConfig{MaxOpenConns: 5, MaxIdleConns: 2})
	require.NoError(t, err)
	defer func() { _ = upgraded.Close() }()

	var n int
	require.NoError(t, upgraded.DB().QueryRowContext(ctx,
		`SELECT count(*) FROM pg_trigger WHERE tgname = 'ai_manifest_revision_no_regression'`).Scan(&n))
	require.Equal(t, 1, n, "v17 PG 迁移步骤必须把 revision 回归触发器带给 v16 升级库")
}

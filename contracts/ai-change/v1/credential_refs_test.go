package aichange

// credential_refs 字段的语义契约测试。
//
// 背景: sensitiveProposalKey 把所有含 "credential" 的键名都判为敏感
// (rejectSecretValues 的防泄密扫描), 而新加的 ProposedChange.CredentialRefs
// 序列化后正是 credential_refs —— 一个合法的"不透明凭据引用列表"会被同一
// 条规则误杀。
//
// 边界必须精确, 因为两边都真:
//   - 防泄密是真的: password / token / secret 这类字段装了材料必须拒;
//   - 引用列表也是真的: 一个变更需要声明它依赖哪些凭据, 否则 manifest 的
//     credential_refs 只能永远为空, 执行过的变更不留凭据消耗记录。
//
// 契约: 放行 credential_refs, 但对其中每一项按引用格式校验(不透明 ID,
// 不能是任意的凭据材料字符串)。这样"宣称引用"能过, "把材料塞进引用"仍被拒。

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func validProposalWithCredentialRefs(t *testing.T, refs []string) map[string]any {
	t.Helper()
	// rejectSecretValues walks an interface{} tree, so a []string value would not
	// match its []interface{} case and the list would be skipped entirely. Store
	// the refs as []any to match what encoding/json actually produces on the
	// production path (parse unmarshal).
	refItems := make([]any, len(refs))
	for i, ref := range refs {
		refItems[i] = ref
	}
	p := map[string]any{
		"schema_version":  "1.0.0",
		"proposal_id":     "p1",
		"revision":        1,
		"tenant_id":       "tenant-a",
		"source":          map[string]any{"system": "opsmesh", "created_at": "2026-01-01T00:00:00Z"},
		"intent":          map[string]any{"summary": "restart", "change_class": "routine"},
		"target_scope":    map[string]any{"environment": "prod", "targets": []any{}},
		"evidence":        []any{},
		"inference":       map[string]any{"model": map[string]any{"model": "m", "provider": "p", "version": "1", "generated_at": "2026-01-01T00:00:00Z"}},
		"risk_hints":      []any{},
		"routing_context": map[string]any{"route": "levee", "risk_floor": "high", "policy_version": "v1", "reason_codes": []any{}},
		"expires_at":      "2027-01-01T00:00:00Z",
		"idempotency_key": "k1",
	}
	pc := map[string]any{"workflow_draft": "x", "rollback_draft": "y"}
	if refs != nil {
		pc["credential_refs"] = refItems
	}
	p["proposed_change"] = pc
	return p
}

// TestCredentialRefs_AcceptedAsOpaqueReferences: 不透明引用列表必须被接受。
func TestCredentialRefs_AcceptedAsOpaqueReferences(t *testing.T) {
	p := validProposalWithCredentialRefs(t, []string{"cred-db-1", "cred-db.2"})
	require.NoError(t, rejectSecretValues(p), "不透明凭据引用不得被当成凭据材料")
}

// TestCredentialRefs_EmptyListAccepted: 空列表是有意义的"不依赖凭据"。
func TestCredentialRefs_EmptyListAccepted(t *testing.T) {
	p := validProposalWithCredentialRefs(t, []string{})
	require.NoError(t, rejectSecretValues(p))
}

// TestCredentialRefs_AbsentAccepted: 不声明该字段是老提案的合法形态。
func TestCredentialRefs_AbsentAccepted(t *testing.T) {
	p := validProposalWithCredentialRefs(t, nil)
	delete(p["proposed_change"].(map[string]any), "credential_refs")
	require.NoError(t, rejectSecretValues(p))
}

// TestCredentialRefs_RejectsCredentialMaterialInsideRefs: 把材料塞进引用
// 列表仍必须被拒 —— 放行的是"引用", 不是"内容"。
//
// The value carries an explicit credential marker (password=) AND spaces,
// which no resource id can contain: the list-item material check rejects it
// before the shape check is even reached.
func TestCredentialRefs_RejectsCredentialMaterialInsideRefs(t *testing.T) {
	p := validProposalWithCredentialRefs(t, []string{"password=hunter2"})
	require.Error(t, rejectSecretValues(p), "引用项必须是引用, 不能是凭据材料本身")
}

// TestSecretFields_StillRejected: 真正的凭据材料字段照旧拒绝, 放行
// credential_refs 不能削弱原有的防泄密。
func TestSecretFields_StillRejected(t *testing.T) {
	for _, key := range []string{"password", "db_password", "api_token", "client_secret", "authorization_header"} {
		p := validProposalWithCredentialRefs(t, nil)
		p["proposed_change"].(map[string]any)[key] = "value-that-is-material"
		require.Error(t, rejectSecretValues(p),
			"%s 装材料时必须照旧拒绝", key)
	}
}

// TestSensitiveProposalKey_WhitelistsCredentialRefsOnly: 白名单只放行
// credential_refs 这一个拼写, 不扩大到所有含 credential 的键名。
func TestSensitiveProposalKey_WhitelistsCredentialRefsOnly(t *testing.T) {
	assert.False(t, sensitiveProposalKey("credential_refs"), "引用列表字段必须放行")
	assert.True(t, sensitiveProposalKey("credential"), "裸 credential 字段仍敏感")
	assert.True(t, sensitiveProposalKey("db_credential"), "修饰过的仍敏感")
	assert.True(t, sensitiveProposalKey("credential_material"), "不可借白名单放过")
}

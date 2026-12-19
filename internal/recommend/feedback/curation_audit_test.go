package feedback

// 知识策展决策的审计绑定测试。
//
// 背景: docs/plans/ai-change-p0-p1-2026-11.md 第 86 行明确记录
// "候选决策持久化于学习快照, 尚未接入防篡改审计哈希链, 不得把该快照当作
// 审计权威"。策展决策(publish/reject/rollback)此前只写一个明文 JSON 快照
// (os.WriteFile + rename), 没有任何哈希绑定 —— 一个能写文件的人可以改掉
// 决策历史, 而下游把它当权威引用。
//
// 本测试固定三条契约:
//   1. 配置了 AuditStore 时, 每次策展决策必须落一条审计行 —— 缺一条就是
//      决策脱离了哈希链;
//   2. 审计行必须携带决策本体(候选 ID、操作者、结果), 否则链上只有
//      "发生过某事" 而无法复核"是什么事";
//   3. 未配置 AuditStore 时行为不变(不报错、不阻塞), 让 CLI 等只读路径
//      与无 store 的部署保持可用。
//
// 失败语义: 审计写失败不阻塞决策本身(与 audit.Record 的非致命语义一致),
// 但必须让调用方知道它没留下证据 —— 用 LastAuditErr 暴露。

import (
	"context"
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/recommend"
	"github.com/nexus/levee/internal/state"
)

// curationAuditStore 是审计 store 的测试替身。它内嵌 nil 的 state.Store,
// 因此必须实现 audit.Record 真正会碰到的方法：CreateAudit 落行，以及
// SealTail 现在需要的未封行筛选 / 前驱 / 分页 / 回写 / 封链锁。锁方法
// 直接返回成功（单 goroutine 测试，不需要真实互斥）；链上的行保存在
// 内存里，所以 SealTail 能真的把它封完而不是被空页永远留在未封状态。
// 哈希链本身的正确性由 internal/audit 的测试负责, 这里只关心"策展决策
// 有没有触发一次审计写入"。
type curationAuditStore struct {
	state.Store
	audits []*state.Audit
	failOn bool
}

func (s *curationAuditStore) CreateAudit(ctx context.Context, a *state.Audit) error {
	if s.failOn {
		return errors.New("audit store down")
	}
	s.audits = append(s.audits, a)
	return nil
}

// ListAuditChainPage 返回空页: 一个还没有行的链, Seal 遍历到空页即结束。
func (s *curationAuditStore) ListAuditChainPage(_ context.Context, after *state.AuditCursor, _ int, _ string) ([]*state.Audit, error) {
	if s.failOn {
		return nil, errors.New("audit store down")
	}
	var out []*state.Audit
	for _, a := range s.sorted() {
		if after == nil || a.Timestamp.After(after.Timestamp) ||
			(a.Timestamp.Equal(after.Timestamp) && a.ID > after.ID) {
			out = append(out, a)
		}
	}
	return out, nil
}

// sorted returns the fake's rows in the chain's (Timestamp, ID) order.
func (s *curationAuditStore) sorted() []*state.Audit {
	rows := append([]*state.Audit(nil), s.audits...)
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].Timestamp.Equal(rows[j].Timestamp) {
			return rows[i].Timestamp.Before(rows[j].Timestamp)
		}
		return rows[i].ID < rows[j].ID
	})
	return rows
}

func (s *curationAuditStore) FirstUnsealedAudit(_ context.Context, _ string) (*state.Audit, error) {
	for _, a := range s.sorted() {
		if a.CurrHash == "" {
			return a, nil
		}
	}
	return nil, nil
}

func (s *curationAuditStore) AuditChainPredecessor(_ context.Context, before state.AuditCursor, _ string) (*state.Audit, error) {
	var pred *state.Audit
	for _, a := range s.sorted() {
		if a.Timestamp.After(before.Timestamp) || (a.Timestamp.Equal(before.Timestamp) && a.ID >= before.ID) {
			break
		}
		pred = a
	}
	return pred, nil
}

func (s *curationAuditStore) UpdateAuditChain(_ context.Context, id, prevHash, currHash string) error {
	for _, a := range s.audits {
		if a.ID == id {
			a.PrevHash = prevHash
			a.CurrHash = currHash
			return nil
		}
	}
	return errors.New("audit row not found")
}

// Seal-lock methods: the fake is single-goroutine; granting the lock and
// accepting the conditional delete is enough for SealTail to proceed.
func (s *curationAuditStore) GetLockByScope(_ context.Context, _ string) (*state.Lock, error) {
	return nil, nil
}

func (s *curationAuditStore) CreateLock(_ context.Context, _ *state.Lock) error { return nil }

func (s *curationAuditStore) UpdateLockOwnedBy(_ context.Context, _ string, _ string, _ int, _ time.Time) (int64, error) {
	return 0, nil
}

func (s *curationAuditStore) DeleteLockByIDAndOwner(_ context.Context, _ string, _ string) (bool, error) {
	return true, nil
}

// newCuratedLearner 造一个已产生待审候选的学习者, 返回 learner 与候选。
func newCuratedLearner(t *testing.T, store state.Store) (*FeedbackLearner, *KnowledgeCandidate) {
	t.Helper()
	l := NewFeedbackLearner(FeedbackLearnerConfig{
		KnowledgeBase: recommend.NewKnowledgeBaseWithDefaults(),
		AuditStore:    store,
	})
	rec, err := l.RecordAndLearn(sampleOutcome(true))
	require.NoError(t, err)
	require.NotEmpty(t, rec.CandidateID)
	c, err := l.GetCandidate(rec.CandidateID)
	require.NoError(t, err)
	return l, c
}

func TestCandidatePublishWritesAuditRow(t *testing.T) {
	store := &curationAuditStore{}
	l, c := newCuratedLearner(t, store)
	require.NotNil(t, c)

	_, err := l.PublishCandidate(c.ID, "alice", "lab run reproduced", c.Version)
	require.NoError(t, err)

	require.Len(t, store.audits, 1, "每次策展决策必须落一条审计行")
	a := store.audits[0]
	assert.Equal(t, "alice", a.Actor, "审计行必须记录操作者")
	assert.Equal(t, c.ID, a.Target, "审计行必须记录决策目标")
	assert.NotEmpty(t, a.Action, "审计行必须标明动作")
	assert.NotEmpty(t, a.Result, "审计行必须记录结果")
}

func TestCandidateRejectWritesAuditRow(t *testing.T) {
	store := &curationAuditStore{}
	l, c := newCuratedLearner(t, store)

	_, err := l.RejectCandidate(c.ID, "alice", "not enough evidence", c.Version)
	require.NoError(t, err)

	require.Len(t, store.audits, 1, "拒绝也是策展决策, 同样要留证")
	assert.Equal(t, c.ID, store.audits[0].Target)
}

func TestCandidateRollbackWritesAuditRow(t *testing.T) {
	store := &curationAuditStore{}
	l, c := newCuratedLearner(t, store)

	published, err := l.PublishCandidate(c.ID, "alice", "verified", c.Version)
	require.NoError(t, err)
	_, err = l.RollbackCandidate(c.ID, "alice", "caused regression", published.Version)
	require.NoError(t, err)

	require.Len(t, store.audits, 2, "发布与回退各留一条")
	assert.Equal(t, c.ID, store.audits[1].Target, "回退的审计行绑定同一候选")
}

func TestCandidateAuditFailureDoesNotBlockDecision(t *testing.T) {
	store := &curationAuditStore{failOn: true}
	l, c := newCuratedLearner(t, store)

	_, err := l.PublishCandidate(c.ID, "alice", "verified", c.Version)
	require.NoError(t, err, "审计故障不得阻塞策展决策本身")
	assert.NotNil(t, l.LastAuditErr(), "审计失败必须暴露给调用方")
}

func TestNilAuditStoreKeepsBehavior(t *testing.T) {
	l := NewFeedbackLearner(FeedbackLearnerConfig{
		KnowledgeBase: recommend.NewKnowledgeBaseWithDefaults(),
	})
	rec, err := l.RecordAndLearn(sampleOutcome(true))
	require.NoError(t, err)
	c, err := l.GetCandidate(rec.CandidateID)
	require.NoError(t, err)
	require.NotNil(t, c)

	_, err = l.PublishCandidate(c.ID, "alice", "verified", c.Version)
	assert.NoError(t, err, "没有 AuditStore 时行为不变")
	assert.Nil(t, l.LastAuditErr(), "没有 AuditStore 时不应有审计错误")
}

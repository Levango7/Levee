package main

// serve 启动时的审计哈希链全量校验。
//
// 背景: audit.VerifyResult 的 ChainVerifier.Verify 是单 run 接口(空 runID
// 返回 ErrEmptyRunID), CLI 侧 levee audit verify 靠人手动触发。链一旦被
// 篡改, 没有人跑命令就永远不会被发现 —— 本文件把它变成 serve 的启动动作。
//
// 设计取舍:
//   - 异步: 全量重算对大 store 是秒级操作, 不能挡在监听端口之前。
//   - 只报不拦: 链破损说明历史 trace 可信度受损, 但服务仍可用 —— 与
//     audit.Record 的非致命语义一致; 阻塞启动只会逼运维"带病静默运行"。
//   - RunFilter{Limit: 0}: 校验是运维动作, 接受全表遍历的代价; 未来
//     run 数到十万级时再加分页。

import (
	"context"
	"errors"
	"fmt"

	"github.com/nexus/levee/internal/audit"
	"github.com/nexus/levee/internal/state"
)

// auditChainSummary 是一次全量链校验的结果, 供测试断言与启动日志使用。
type auditChainSummary struct {
	TotalRuns int      // store 里的 run 总数
	Verified  int      // 有 trace 且完成校验的 run 数
	NoTraces  int      // 无 trace 的 run 数(跳过)
	Broken    []string // 链破损的 run id
	VerifyErr []string // 基础设施级校验错误(非篡改), 按 run 记录
}

// verifyAllAuditChains 遍历所有 run, 逐个校验审计哈希链。它不修改 store,
// 也不产生副作用 —— 调用方(serve 启动)负责把 summary 写进日志。
func verifyAllAuditChains(ctx context.Context, store state.Store) (*auditChainSummary, error) {
	runs, err := store.ListRuns(ctx, state.RunFilter{})
	if err != nil {
		return nil, fmt.Errorf("audit chain check: list runs: %w", err)
	}
	summary := &auditChainSummary{TotalRuns: len(runs)}
	if len(runs) == 0 {
		return summary, nil
	}
	verifier, err := audit.NewChainVerifier(store)
	if err != nil {
		return nil, fmt.Errorf("audit chain check: create verifier: %w", err)
	}
	for _, run := range runs {
		result, verr := verifier.Verify(ctx, run.ID)
		switch {
		case verr == nil:
			summary.Verified++
			if !result.Valid {
				summary.Broken = append(summary.Broken, run.ID)
			}
		case errors.Is(verr, audit.ErrNoTraces):
			summary.NoTraces++
		default:
			summary.VerifyErr = append(summary.VerifyErr,
				fmt.Sprintf("%s: %v", run.ID, verr))
		}
	}
	return summary, nil
}

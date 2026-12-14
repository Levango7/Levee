package grpc

// LEV-P1-01: MySQL 复制延迟提案模板与编译路径的 LEVEE 侧静态门槛。
//
// 运行时前置（GTID 覆盖 / 目标 super_read_only / relay 排空 / 候选可写）
// 已由 internal/executor/modules/mysql 的 replicaSwitch 自身拒绝, 这里绝不
// 重复。编译期只拦两类"结构上就不该被计划"的提案：
//
//  1. 无证据不编译 —— "AI 说主库延迟了" 不是机器事实。引用
//     mysql.replica_switch 的提案必须携带至少一条证据引用, 否则切换的
//     理由链在审批开始之前就断了。
//  2. 候选/确认缺失 —— 没有非空 new_primary（切给谁）与 confirm（是否
//     显式确认）的 replica_switch 步骤, 编译期就是 needs_repair, 不该
//     等到执行时才炸。
//
// 门槛只对使用 mysql.replica_switch 的工作流生效：其他动作的证据强制是
// OPS-P1-01 证据包与 AI 侧的职责边界, 不是 LEVEE 编译期的普遍规则。

import (
	"strings"

	aichange "github.com/nexus/levee/contracts/ai-change/v1"
	"github.com/nexus/levee/internal/dsl"
)

// proposalReplicaTemplateIssue 返回 replica_switch 提案的第一个结构问题;
// 返回 nil 表示模板可以继续编译（或与本门槛无关）。
func proposalReplicaTemplateIssue(wf *dsl.Workflow, proposal *aichange.ChangeProposal) *aichange.ErrorItem {
	if wf == nil {
		return nil
	}
	if !workflowUsesReplicaSwitch(wf) {
		return nil
	}
	if proposal == nil || len(proposal.Evidence) == 0 {
		return &aichange.ErrorItem{
			Code: "evidence_required", Retryable: false,
			Message: "proposal references mysql.replica_switch but carries no evidence; replica lag must be evidenced before a switch can be planned",
		}
	}
	for _, step := range wf.Steps {
		if step.Module != "mysql" || step.Action != "replica_switch" {
			continue
		}
		if replicaStepArgBlank(step.Args, "new_primary") || replicaStepArgBlank(step.Args, "confirm") {
			return &aichange.ErrorItem{
				Code: "replica_template_incomplete", Retryable: false,
				Message: "mysql.replica_switch steps must declare a non-empty new_primary candidate and an explicit confirm",
			}
		}
	}
	return nil
}

// workflowUsesReplicaSwitch 判断工作流是否引用了 replica_switch 动作。
func workflowUsesReplicaSwitch(wf *dsl.Workflow) bool {
	for _, step := range wf.Steps {
		if step.Module == "mysql" && step.Action == "replica_switch" {
			return true
		}
	}
	return false
}

// replicaStepArgBlank 报告参数是否缺失或为空白（模板展开后的空候选）。
func replicaStepArgBlank(args map[string]any, key string) bool {
	value, ok := args[key]
	if !ok || value == nil {
		return true
	}
	text, ok := value.(string)
	if !ok {
		return false // 非字符串交给 typechecker/运行时报错, 不越权
	}
	return strings.TrimSpace(text) == ""
}

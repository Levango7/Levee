package main

// The generated half of docs/recovery-capability-matrix.md.
//
// Every column has one owner in code:
//   - the action set: the executor's registered modules (the same
//     DefaultExecutor the dispatcher uses — plugin actions are runtime state
//     and are not in this table);
//   - "inherently irreversible": dsl.IsInherentIrreversible, the vocabulary the
//     compile gate and the plan generator both consult;
//   - the automatic snapshot capture: rollback.BuiltinSnapshotDomain, the same
//     function internal/wiring/snapshotter.go calls to choose the capture.
//
// Nothing here is a hand-maintained list, so a new module action or a new
// snapshot domain cannot leave the matrix silently stale.

import (
	"fmt"
	"sort"
	"strings"

	"github.com/nexus/levee/internal/dsl"
	"github.com/nexus/levee/internal/executor"
	"github.com/nexus/levee/internal/rollback"

	// Registering the built-in modules is what makes their Actions() visible.
	_ "github.com/nexus/levee/internal/executor/modules/file"
	_ "github.com/nexus/levee/internal/executor/modules/mysql"
	_ "github.com/nexus/levee/internal/executor/modules/pg"
	_ "github.com/nexus/levee/internal/executor/modules/pkg"
	_ "github.com/nexus/levee/internal/executor/modules/shell"
	_ "github.com/nexus/levee/internal/executor/modules/svc"
	_ "github.com/nexus/levee/internal/executor/modules/user"
)

func renderRecoveryMatrix(_ string) string {
	var b strings.Builder
	b.WriteString("<!-- 本块由 internal/docgen 从执行器动作注册表 / dsl 不可逆词表 / rollback.BuiltinSnapshotDomain 生成；请勿手编。 -->\n")
	b.WriteString("<!-- 刷新：go run ./internal/docgen -->\n")
	b.WriteString("| 动作 | 天然不可逆 | `strategy: snapshot` 时的内置前像采集 |\n")
	b.WriteString("| --- | --- | --- |\n")

	modules := executor.DefaultExecutor().Modules()
	sort.Strings(modules)
	for _, name := range modules {
		mod, ok := executor.DefaultExecutor().Module(name)
		if !ok {
			continue
		}
		actions := append([]string(nil), mod.Actions()...)
		sort.Strings(actions)
		for _, action := range actions {
			full := name + "." + action
			irreversible := "否"
			if dsl.IsInherentIrreversible(name, action) {
				irreversible = "**是**"
			}
			capture := "—（只能靠声明的 `snapshot_paths`）"
			switch rollback.BuiltinSnapshotDomain(name, action) {
			case rollback.SnapshotDomainMySQL:
				capture = "`mysql.schema_snapshot`（仅 DDL-only 步骤）"
			case rollback.SnapshotDomainPostgres:
				capture = "`pg.schema_snapshot*`（按表：DDL / 行 / 混合）"
			}
			fmt.Fprintf(&b, "| `%s` | %s | %s |\n", full, irreversible, capture)
		}
	}
	return b.String()
}

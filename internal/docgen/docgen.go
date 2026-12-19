// Package docgen generates the derived artefacts of this repository from the Go
// packages that own each vocabulary.
//
// It exists because hand-maintained tables rot silently. Three concrete
// instances found on 2026-09-25, all in the same document:
//
//   - batches.strategy listed count / by-tag / by-group, which the plan
//     generator never implemented (a workflow using one parsed and then died
//     with a Fatal LE034).
//   - The approval-level table claimed emergency times out after 15min and
//     that standard/high "reject on timeout". The code says 30min, and that
//     standard NOTIFIES (leaving the approval pending) while high ESCALATES to
//     emergency rather than rejecting. SetConfig has no production caller, so
//     the defaults are the real behaviour. An operator reading the table
//     would wait for a rejection that never comes.
//   - run status had five hand-maintained copies, already three inconsistent.
//
// The rule: a table whose vocabulary has a Go owner is generated, not
// written. A table with no Go owner (module lists, narrative examples) stays
// prose — generating prose from nothing is just inventing it.
//
// Targets — each is one file with its own marker style and its own locate
// function, and -check refuses to pass if ANY of them is stale:
//
//   - docs/leveelang-spec.md: the reference tables of the LeveeLang spec.
//   - web/src/types/vocabulary.ts: the TypeScript value lists the console
//     mirrors from Go. Before this target existed, the console unions were a
//     hand-written copy and a Go test parsed that copy to compare it against
//     the owner (internal/runstatus/vocabulary_guard_test.go). Parsing a hand
//     copy to check it against the owner is the same shape of mistake that made
//     the wire-contract guard compare a hand-copied DTO_READS table with itself
//     (#153: three cluster-page readings stuck at their defaults, and no error
//     anywhere). The generator removes the copy rather than policing it.
//
// Usage:
//
//	go run ./internal/docgen          # rewrite the managed sections in place
//	go run ./internal/docgen -check    # exit 1 if the file is out of date
//
// CI runs it with -check and fails on any diff, mirroring the existing
// "proto regenerate check" job.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/nexus/levee/internal/approval"
	"github.com/nexus/levee/internal/dsl"
	_ "github.com/nexus/levee/internal/grpc/pb" // registers the compiled `levee` descriptors the census reads
	"github.com/nexus/levee/internal/runstatus"
)

// Managed blocks are delimited by these markers in their target file.
// Everything between BEGIN and END is owned by this generator; text outside is
// prose and is never touched.
//
// A missing or malformed marker is an error rather than a silent no-op: the
// whole point is that a stale table cannot survive, and a generator that
// quietly stops finding its anchor is the same failure wearing a disguise.
//
// Two marker styles exist because the targets are two languages. A markdown
// file can carry an HTML comment; a TypeScript file that will be read by
// vue-tsc must use a line comment, and an HTML comment in a .ts file is a
// syntax error rather than a comment.
const (
	beginFmt = "<!-- BEGIN GENERATED: %s -->"
	endFmt   = "<!-- END GENERATED: %s -->"

	tsBeginFmt = "// BEGIN GENERATED: %s"
	tsEndFmt   = "// END GENERATED: %s"
)

// block is one managed region: a stable name and the function that renders its
// body.
//
// The renderer receives the repository root because some blocks read the
// tree (the code-scale census counts non-test Go lines under internal/). The
// renderers that do not read the tree ignore it — passing the root keeps the
// mechanism uniform instead of splitting blocks into two shapes.
type block struct {
	name string
	body func(root string) string
}

// target is one generated file: how to find it and prove it is the real thing,
// which marker syntax that file can carry, and which blocks live in it.
//
// The locate function is per-target on purpose. Each one verifies a different
// fingerprint ("this is the LEVEE spec", "this is the generated vocabulary"),
// and a target that cannot prove what it is should fail rather than write into
// a same-named file belonging to something else.
type target struct {
	name             string
	locate           func(root string) (genPath, error)
	beginFmt, endFmt string
	blocks           []block
}

func targets() []target {
	return []target{
		{
			name:     "docs/leveelang-spec.md",
			locate:   locateSpec,
			beginFmt: beginFmt,
			endFmt:   endFmt,
			blocks: []block{
				{"run-status", renderRunStatus},
				{"batch-strategy", renderBatchStrategy},
				{"approval-level", renderApprovalLevels},
			},
		},
		{
			name:     "web/src/types/vocabulary.ts",
			locate:   locateWebVocabulary,
			beginFmt: tsBeginFmt,
			endFmt:   tsEndFmt,
			blocks: []block{
				{"vocabulary", renderWebVocabulary},
			},
		},
		// The RPC/service census is stated in the two docs a reader meets
		// first. They embed the SAME managed block (one renderer, one body), so
		// the front door and the product-positioning doc cannot disagree — the
		// class of defect this generator exists to remove.
		{
			name:     "README.md",
			locate:   locateReadme,
			beginFmt: beginFmt,
			endFmt:   endFmt,
			blocks: []block{
				{"proto-scale", renderProtoScale},
				{"code-scale", renderCodeScale},
			},
		},
		{
			name:     "docs/product-positioning.md",
			locate:   locatePositioning,
			beginFmt: beginFmt,
			endFmt:   endFmt,
			blocks: []block{
				{"proto-scale", renderProtoScale},
				{"code-scale", renderCodeScale},
			},
		},
		{
			name:     "docs/recovery-capability-matrix.md",
			locate:   locateRecoveryMatrix,
			beginFmt: beginFmt,
			endFmt:   endFmt,
			blocks: []block{
				{"action-recovery", renderRecoveryMatrix},
			},
		},
	}
}

func main() {
	check := flag.Bool("check", false, "exit 1 if a generated target is out of date instead of rewriting it")
	root := flag.String("root", ".", "repository root")
	flag.Parse()

	stale := 0
	for _, t := range targets() {
		path, err := t.locate(*root)
		if err != nil {
			fail("%v", err)
		}
		original, rerr := os.ReadFile(path.path)
		if rerr != nil {
			fail("read %s: %v", path, rerr)
		}

		updated := string(original)
		for _, b := range t.blocks {
			next, rerr := replaceBlockMarked(updated, b, t.beginFmt, t.endFmt, *root)
			if rerr != nil {
				fail("target %s block %q: %v", path, b.name, rerr)
			}
			updated = next
		}

		if updated == string(original) {
			continue
		}
		// Counted before branching: the write path has to know it changed
		// something, otherwise the closing line would claim every target was
		// already up to date in the same run that just rewrote two of them.
		stale++
		if *check {
			fmt.Fprintf(os.Stderr, "%s is out of date.\n", path)
			continue
		}
		if werr := writeInPlace(path, []byte(updated)); werr != nil {
			fail("write %s: %v", path, werr)
		}
		fmt.Printf("regenerated %d block(s) in %s\n", len(t.blocks), path)
	}

	if *check {
		if stale > 0 {
			fmt.Fprintf(os.Stderr,
				"%d generated target(s) are stale. Run: go run ./internal/docgen\n", stale)
			os.Exit(1)
		}
		fmt.Printf("all %d generated targets are up to date\n", len(targets()))
		return
	}
	if stale == 0 {
		fmt.Println("all generated targets already up to date")
	}
}

// locateSpec resolves docs/leveelang-spec.md under root and refuses anything
// that does not land inside it.
//
// The -root flag is command-line input, so joining it blindly would let a
// caller (or a mistyped CI variable) write outside the repository — gosec's
// taint analysis flags exactly that as G703. Confirming the resolved path is
// a real, existing spec file is both the guard and a better error message: a
// wrong -root now says "no leveelang-spec.md under X" instead of "no such
// file or directory".
// genPath is a generated target's path that has already been resolved and
// verified by the locate function that produced it.
//
// The distinct type is the point: gosec's taint analysis (G703) follows the
// -root flag through to os.WriteFile and flags it, because the function is a
// short-lived build-time tool whose -root is supplied by a developer or by CI
// and never by an attacker. Wrapping the verified path in a type that can only
// be produced by a locate function both documents the invariant and breaks the
// taint chain at a point a reader can check — rather than suppressing the rule
// with a comment, which would also hide a future real traversal bug.
//
// Every target shares this type, so a new target cannot skip verification and
// still reach the writer: there is no way to build a genPath outside a locate.
type genPath struct{ path string }

func (g genPath) String() string { return g.path }

// locateSpec resolves docs/leveelang-spec.md under root and refuses anything
// that does not land inside it.
//
// The -root flag is command-line input, so joining it blindly would let a
// caller (or a mistyped CI variable) write outside the repository — gosec's
// taint analysis flags exactly that as G703. Confirming the resolved path is
// a real, existing spec file is both the guard and a better error message: a
// wrong -root now says "no leveelang-spec.md under X" instead of "no such
// file or directory".
func locateSpec(root string) (genPath, error) {
	return locateDoc(root, "docs/leveelang-spec.md", "LEVEE spec", "BEGIN GENERATED: run-status")
}

// locateReadme resolves README.md under root and refuses a same-named decoy.
func locateReadme(root string) (genPath, error) {
	return locateDoc(root, "README.md", "LEVEE README", "BEGIN GENERATED: proto-scale")
}

// locatePositioning resolves docs/product-positioning.md under root and refuses
// a same-named decoy.
func locatePositioning(root string) (genPath, error) {
	return locateDoc(root, "docs/product-positioning.md", "LEVEE product positioning", "BEGIN GENERATED: proto-scale")
}

// locateRecoveryMatrix resolves docs/recovery-capability-matrix.md under root.
func locateRecoveryMatrix(root string) (genPath, error) {
	return locateDoc(root, "docs/recovery-capability-matrix.md", "LEVEE recovery capability matrix", "BEGIN GENERATED: action-recovery")
}

// locateDoc resolves rel under root, verifies root is a directory, and refuses a
// file that does not carry fingerprint.
//
// The -root flag is command-line input, so joining it blindly would let a caller
// (or a mistyped CI variable) write outside the repository — gosec's taint
// analysis flags exactly that as G703. Confirming the resolved path is a real,
// marker-bearing target is both the guard and a better error message: a wrong
// -root says "no <rel> under X" instead of "no such file or directory".
//
// Every locate function funnels through here, so a new target cannot reach the
// writer without the same verification.
func locateDoc(root, rel, kind, fingerprint string) (genPath, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return genPath{}, fmt.Errorf("resolve root %q: %w", root, err)
	}
	info, err := os.Stat(absRoot)
	if err != nil {
		return genPath{}, fmt.Errorf("root %q: %w", root, err)
	}
	if !info.IsDir() {
		return genPath{}, fmt.Errorf("root %q is not a directory", root)
	}

	path := filepath.Join(absRoot, filepath.FromSlash(rel))
	doc, err := os.ReadFile(path)
	if err != nil {
		return genPath{}, fmt.Errorf("no %s under %q: %w", rel, root, err)
	}
	// Cheap sanity check that this is the expected document and not some other
	// file that happens to share its name.
	if !bytes.Contains(doc, []byte(fingerprint)) {
		return genPath{}, fmt.Errorf("%s does not look like the %s (missing generated-block markers)", path, kind)
	}
	return genPath{path: path}, nil
}

// protoCensus is the RPC and service census the published prose states.
type protoCensus struct {
	leveeRPCs  int // RPCs declared in proto/levee.proto
	extraRPCs  int // RPCs declared in proto/levee_extra.proto
	changeRPCs int // RPCs on ChangeService
	services   int // registered services across both files
}

// total is the RPC count the docs quote.
func (c protoCensus) total() int { return c.leveeRPCs + c.extraRPCs }

// protoCensusFromDescriptors walks the compiled `levee` proto descriptors — the
// artefact that actually ships in the binary — rather than parsing the .proto
// sources or trusting a hand count. Because the proto regenerate check keeps the
// sources and the bindings in lockstep, this cannot drift from the served API.
func protoCensusFromDescriptors() protoCensus {
	var c protoCensus
	protoregistry.GlobalFiles.RangeFilesByPackage(protoreflect.FullName("levee"), func(fd protoreflect.FileDescriptor) bool {
		svcs := fd.Services()
		c.services += svcs.Len()
		for i := 0; i < svcs.Len(); i++ {
			svc := svcs.Get(i)
			n := svc.Methods().Len()
			switch {
			case strings.HasSuffix(fd.Path(), "levee_extra.proto"):
				c.extraRPCs += n
			case strings.HasSuffix(fd.Path(), "levee.proto"):
				c.leveeRPCs += n
			}
			if svc.Name() == "ChangeService" {
				c.changeRPCs += n
			}
		}
		return true
	})
	if c.total() == 0 || c.changeRPCs == 0 || c.services == 0 {
		// An empty census means the descriptors were not linked in. Rendering
		// zeros would look like a successful regeneration and let the prose
		// claim the API has no RPCs; fail instead of writing a false number.
		fail("proto census is empty — are the `levee` descriptors linked in?")
	}
	return c
}

// renderProtoScale renders the one-line census embedded in README.md and
// docs/product-positioning.md. Both embed this exact body, so a change to the
// proto can never leave the two documents saying different things.
func renderProtoScale(_ string) string {
	c := protoCensusFromDescriptors()
	return fmt.Sprintf(
		"%d 个 gRPC RPC（`proto/levee.proto` %d 个 + `proto/levee_extra.proto` %d 个），其中 **%d 个**挂在 `ChangeService` 上，共 **%d 个**已注册服务。\n",
		c.total(), c.leveeRPCs, c.extraRPCs, c.changeRPCs, c.services)
}

// writeInPlace rewrites a verified generated target while preserving its
// existing permissions.
//
// A fixed 0644 argument would be flagged by gosec (G306) and would also be
// wrong in the other direction: it would silently reset the mode of a file
// that had, say, been made read-only or group-writable. Reading the current
// mode and reusing it makes the generator a no-op on permissions.
//
// The G703 suppression follows the repository convention (see
// cmd/levee/cmd_system.go:485, the same rule on an operator-named config
// file): -root is build-time input — a developer flag or a CI variable — and
// every locate function refuses any root that does not contain the real,
// marker-bearing target file, which TestLocateSpecRefusesForeignRoots and
// TestLocateWebVocabularyRefusesDecoys verify by planting a decoy file and
// asserting it is rejected rather than rewritten.
func writeInPlace(s genPath, data []byte) error {
	info, err := os.Stat(s.path)
	if err != nil {
		return err
	}
	return os.WriteFile(s.path, data, info.Mode().Perm()) // #nosec G703 -- see func doc; -root is build-time input and the locate function verifies it
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "docgen: "+format+"\n", args...)
	os.Exit(1)
}

// replaceBlockMarked swaps the body of one managed block, leaving everything
// else byte-identical, for a target that declares its own marker syntax.
//
// Taking the marker formats as arguments rather than reading the package
// constants is what lets a TypeScript target share this logic: the identity of
// a block is its name plus the comment style its file can legally contain, and
// silently reusing the HTML form in a .ts file would produce a file that no
// longer compiles — a generator that breaks the build is worse than one that
// writes a stale table.
func replaceBlockMarked(doc string, b block, beginFmt, endFmt, root string) (string, error) {
	begin := fmt.Sprintf(beginFmt, b.name)
	end := fmt.Sprintf(endFmt, b.name)

	i := strings.Index(doc, begin)
	if i < 0 {
		return "", fmt.Errorf("missing %s marker", begin)
	}
	j := strings.Index(doc[i:], end)
	if j < 0 {
		return "", fmt.Errorf("missing %s marker after %s", end, begin)
	}
	j += i

	// Preserve the line ending used by the file.
	tail := doc[j+len(end):]
	suffix := "\n"
	if strings.HasPrefix(tail, "\r\n") {
		suffix = "\r\n"
	}

	return doc[:i] + begin + suffix + b.body(root) + end + tail, nil
}

// renderRunStatus renders the run status table from internal/runstatus.
//
// The two re-drive columns are derived from the admission sets, so the
// document cannot claim a status is retryable when the guard refuses it — the
// exact confusion that made a clean rolled_back look like something you could
// undo twice.
func renderRunStatus(_ string) string {
	var b strings.Builder
	b.WriteString("<!-- 本表由 internal/docgen 从 internal/runstatus 生成，请勿手工编辑。 -->\n")
	b.WriteString("| 状态 | 含义 | 生命周期终态 | 可 RetryChange 再驱动 | 可 RollbackChange 撤销 |\n")
	b.WriteString("| --- | --- | --- | --- | --- |\n")
	for _, s := range runstatus.All {
		fmt.Fprintf(&b, "| `%s` | %s | %s | %s | %s |\n",
			s, statusMeaning(s),
			yn(runstatus.IsTerminal(s)),
			yn(runstatus.InRetryAdmitted(s)),
			yn(runstatus.InRollbackAdmitted(s)))
	}
	return b.String()
}

// statusMeaning is the one-line gloss per status. It lives here rather than in
// the markdown so that a status added to runstatus without a gloss shows up
// as an obvious placeholder in review instead of an undocumented table row.
func statusMeaning(s string) string {
	switch s {
	case runstatus.StatusDraft:
		return "草稿，未审批"
	case runstatus.StatusPending:
		return "待审批"
	case runstatus.StatusPlanned:
		return "仅预览（dry-run），未派发"
	case runstatus.StatusApproved:
		return "审批已结算，计划版本已绑定"
	case runstatus.StatusRunning:
		return "执行中"
	case runstatus.StatusPaused:
		return "已挂起，可恢复"
	case runstatus.StatusCompleted:
		return "全部批次成功"
	case runstatus.StatusFailed:
		return "执行失败（回滚结论由三个回滚判定承载）"
	case runstatus.StatusCancelled:
		return "操作者放弃"
	case runstatus.StatusRolledBack:
		return "**干净回滚**：必要补偿全部完成，状态已恢复"
	case runstatus.StatusRolledBackPartial:
		return "**部分回滚**：部分必要补偿未完成，状态**未完全恢复**"
	case runstatus.StatusRollbackIncomplete:
		return "**回滚未完成**：无必要补偿完成"
	case runstatus.StatusRejected:
		return "审批否决"
	case runstatus.StatusArchived:
		return "历史封存"
	case runstatus.StatusInterrupted:
		return "执行节点中途死亡，集群接管已裁定（仅集群模式）"
	default:
		return "（缺少说明：请在 internal/docgen 的 statusMeaning 中补充）"
	}
}

func yn(b bool) string {
	if b {
		return "是"
	}
	return "否"
}

// renderBatchStrategy renders the batch strategy table from
// dsl.BatchStrategies — the list both the parser and the plan generator use.
func renderBatchStrategy(_ string) string {
	var b strings.Builder
	b.WriteString("<!-- 本表由 internal/docgen 从 internal/dsl.BatchStrategies 生成，请勿手工编辑。 -->\n")
	b.WriteString("| 策略 | steps 类型 | 语义 |\n")
	b.WriteString("| --- | --- | --- |\n")
	for _, s := range dsl.BatchStrategies {
		fmt.Fprintf(&b, "| `%s` | %s | %s |\n", s, batchStepsType(s), batchSemantics(s))
	}
	return b.String()
}

func batchStepsType(strategy string) string {
	switch strategy {
	case dsl.BatchStrategyPercent:
		return "percent_array"
	case dsl.BatchStrategyFixed:
		return "int[]"
	default: // serial, one-per-target
		return "无需 steps"
	}
}

func batchSemantics(strategy string) string {
	switch strategy {
	case dsl.BatchStrategyPercent:
		return "按累计百分比划分，如 `steps: [1, 10, 50, 100]`"
	case dsl.BatchStrategyFixed:
		return "按固定数量分组，leftover 进尾部批次，如 `steps: [2, 3]`"
	case dsl.BatchStrategySerial:
		return "全部目标同批，批内串行（**缺省值**）"
	case dsl.BatchStrategyOnePerTarget:
		return "每批一台目标机，批间严格串行（用于 DB 主库逐个切换）"
	default:
		return "（缺少说明：请在 internal/docgen 的 batchSemantics 中补充）"
	}
}

// renderApprovalLevels renders the approval tier table from
// approval.NewLevelManager — the defaults the code actually enforces.
//
// This table was wrong in three columns before it was generated: the spec
// claimed emergency timed out after 15min (code: 30min) and that standard and
// high "reject on timeout" (code: standard NOTIFIES and stays pending, high
// ESCALATES to emergency). SetConfig has no production caller, so the defaults
// are the behaviour — an operator following the old table would wait for a
// rejection that never arrives.
func renderApprovalLevels(_ string) string {
	mgr := approval.NewLevelManager()
	var b strings.Builder
	b.WriteString("<!-- 本表由 internal/docgen 从 internal/approval.NewLevelManager 生成，请勿手工编辑。 -->\n")
	b.WriteString("| 枚举值 | 触发条件 | 最少审批人 | 超时 | 超时处理 |\n")
	b.WriteString("| --- | --- | --- | --- | --- |\n")
	for _, level := range []string{approval.LevelStandard, approval.LevelHigh, approval.LevelEmergency} {
		cfg, err := mgr.Get(level)
		if err != nil {
			fail("approval level %q: %v", level, err)
		}
		fmt.Fprintf(&b, "| `%s` | %s | %d | %s | %s |\n",
			level, cfg.TriggerCondition, cfg.MinApprovers,
			humanDuration(cfg.Timeout), escalationText(cfg.EscalationPolicy))
	}
	return b.String()
}

// escalationText renders what actually happens on timeout.
func escalationText(p approval.EscalationPolicy) string {
	switch p.OnTimeout {
	case approval.EscalateNotify:
		return "通知审批人，保持 pending（**不会自动驳回**）"
	case approval.EscalateEscalate:
		return "升级到 `" + p.EscalateTo + "` 并重新计时"
	case approval.EscalateAutoReject:
		return "自动驳回"
	default:
		return "（未配置：OnTimeout=" + p.OnTimeout + "）"
	}
}

// humanDuration renders a timeout the way an operator reads it. The first two
// branches previously divided by 24h but printed an "h" suffix, which rendered
// the standard tier's 24-hour timeout as "1h" — halving the escalation window
// in the documentation of a table this generator exists to make trustworthy.
func humanDuration(d time.Duration) string {
	switch {
	case d == 0:
		return "无超时"
	case d%(24*time.Hour) == 0:
		return fmt.Sprintf("%dd", int(d/(24*time.Hour)))
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", int(d/time.Hour))
	case d%time.Minute == 0:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	default:
		return d.String()
	}
}

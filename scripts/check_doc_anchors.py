#!/usr/bin/env python3
"""Fail-closed liveness check for `path:line` anchors in the live ledgers.

Why this exists: the repository's own ledgers are what the next agent steers by,
and a dead anchor sends them to a line that no longer exists.  One round of
review on 2026-11-01 turned up five ledger statements that had drifted from the
code, and none of them could have been caught by CI — CI checks code, not
documentation.  This is the cheap half of that gap: it proves an anchor still
*points somewhere*, not that the sentence around it is still *true*.

The other half lives in `CLAIMS` below.  For the assertions someone has curated,
it also proves the *sentence* — "X landed in file F", "Y is not implemented" —
still matches the code, by requiring a named token to be present (or absent) in
the named file.  Liveness and truth are separate because they fail for different
reasons and send the reader to different fixes: a dead anchor means the ledger
points at nothing, a broken claim means the code moved out from under a sentence
that reads as current.

Scope is declared, not discovered.  Scanning every markdown file under docs/
sounds better than it is: dated snapshots (docs/quality-hardening-2026-09.md,
docs/review-report.md, ...) are frozen records whose anchors are expected to rot,
and most "missing file" hits elsewhere are bare filenames (`store.go`) that match
a dozen packages.  Both classes would force churn on files whose whole point is
to stay as written.  So the live set below is explicit, anchors inside it must be
path-qualified, and widening the set is a one-line change — plus bumping
MIN_ANCHORS so an accidentally-empty scan cannot pass.

Deliberately NOT checked: fenced code blocks.  Samples inside ``` fences are
illustrations (`examples/workflows/x.yaml`) and treating them as references would
make the gate lie in the other direction.  That rule is enforced by a test with a
synthetic sample, so it cannot quietly disappear.

Exit codes follow internal/agentboard's convention: 0 clean, 1 problems found,
2 the check itself could not run (missing file, empty scope).  Reporting "every
anchor is dead" when the answer is "I could not read the docs" would send the
reader to the wrong fix.

Usage:
    python scripts/check_doc_anchors.py [--root .]
"""

from __future__ import annotations

import argparse
import re
import sys
from pathlib import Path
from typing import NamedTuple

# The ledgers an agent actually steers by. Adding one here is the whole scope
# change; keep MIN_ANCHORS in step with it or the floor stops being meaningful.
LIVE_DOCS = (
    "docs/product-roadmap.md",
    "docs/blocked-items.md",
    "docs/levee-api.md",
    "docs/product-positioning.md",
    # The front door.  It carries one path:line anchor today (the docgen
    # proto-scale block is generated, not hand-written), so admitting it costs
    # the gate one more reference to keep alive and buys the page every reader
    # actually starts from.  Its generated block is not an anchor — docgen
    # regenerates it, and `docs regenerate check` owns its freshness.
    "README.md",
    "AGENTS.md",
    "CONTRIBUTING.md",
)

# Anchors must carry at least one path separator: a bare `store.go:12` cannot be
# resolved unambiguously (the repo has a dozen), and guessing would produce the
# wrong verdict in both directions.
ANCHOR = re.compile(
    r"(?<![\w./-])"
    r"((?:[\w.-]+/)+[\w.-]+\.(?:go|ts|vue|proto|sql|md|yml|yaml|sh|json|toml|py|tpl))"
    r":(\d+)(?:-(\d+))?"
)

FENCE = re.compile(r"^\s*(```|~~~)")

# Airbag: the live set currently carries ~27 anchors. If a refactor silently
# stops matching them, "no problems" must not be the verdict.
MIN_ANCHORS = 20


class Claim(NamedTuple):
    """One ledger assertion about the code, checkable by a token search.

    `ledger` and `what` are for the failure message — which live doc makes the
    claim, and what it asserts.  They are not themselves checked: a claim is
    *declared* here, not scraped from prose (scraping would guess a keyword per
    sentence and get the wrong one in both directions).

    `path` is a file OR a directory (a directory is searched recursively; see
    `scope_files`).  `keyword` is the token that must appear in the scope when
    `mode == "present"`, must not appear when `mode == "absent"`, and is
    unused ("") when `mode == "gone"` (the assertion there is about the scope's
    existence, not its contents).

    A NamedTuple rather than a dataclass on purpose: the guard is loaded by
    tests through `importlib` under a name that is not in `sys.modules`, and a
    frozen dataclass then crashes in `dataclasses._is_type` reaching for the
    module it cannot find.
    """

    ledger: str
    what: str
    path: str
    keyword: str
    mode: str = "present"


# The curated half.  Every row was true when it was added and is re-checked on
# every CI run; a row going red means the code changed under a sentence the
# ledgers still read as current.  This is deliberately a subset of the ledgers'
# assertions — extend it as more claims acquire a machine-checkable shape.
#
# `drift scan` is the one negative row: `docs/levee-api.md` §6 and
# `docs/product-roadmap.md` both record that it was never registered, and the
# gate now fails if a `scan` command ever appears without the ledgers moving.
CLAIMS: tuple[Claim, ...] = (
    Claim(
        "docs/product-roadmap.md",
        "rollback 后验证已装配到每次 run",
        "internal/wiring/run.go",
        "NewPostRollbackVerifier",
    ),
    Claim(
        "docs/product-roadmap.md",
        "registry 与库存 labels 的不一致可被检出",
        "internal/inventory/ownership.go",
        "LabelConflicts",
    ),
    Claim(
        "docs/product-roadmap.md",
        "变更日历已装进 serve",
        # PR #591 split: serve-side assembly moved to serve_build.go, the
        # CLI-side path kept calendar wiring in engine_cli.go. The claim
        # anchors the symbol, so it follows the file that now carries it.
        "cmd/levee/engine_cli.go",
        "WithChangeCalendar",
    ),
    Claim(
        "docs/product-roadmap.md",
        "日历门禁在 plan 与 apply 两处前向路径消费",
        "internal/wiring/calendar_gate.go",
        "AssertNotFrozen",
    ),
    Claim(
        "docs/product-roadmap.md",
        "回滚路径刻意豁免日历门禁（结构测试钉住）",
        "internal/wiring/calendar_gate_test.go",
        "TestCalendarGateIsForwardOnly",
    ),
    Claim(
        "docs/product-roadmap.md",
        "approval 观察者改为扇出（不再互相挤掉）",
        "internal/grpc/change_service_options.go",
        "WithApprovalCreateObserver",
    ),
    Claim(
        "docs/product-roadmap.md",
        "LE103：未声明幂等的 undo 步骤发编译期提示",
        "internal/dsl/compile_warnings.go",
        "codeNonIdempotentUndo",
    ),
    Claim(
        "docs/product-roadmap.md",
        "human 门禁的 approver 已装进 serve",
        "cmd/levee/serve_build.go",  # PR #591 split: out of cmd_serve.go
        "WithGateApprover",
    ),
    Claim(
        "docs/product-roadmap.md",
        "插件执行面接缝存在（notifier/module/channel 共用）",
        "cmd/levee/serve_build.go",  # PR #591 split: out of cmd_serve.go
        "installPluginExecutionSurfaces",
    ),
    Claim(
        "docs/product-roadmap.md",
        "input 取值供给已实现（LE004 随之撤回）",
        "internal/dsl/inputs.go",
        "func ResolveInputs",
    ),
    Claim(
        "docs/levee-api.md",
        "drift detect 是已注册命令",
        "cmd/levee/cmd_drift.go",
        '"detect"',
    ),
    Claim(
        "docs/blocked-items.md",
        "通道插件会话池已交付",
        "internal/plugin/session.go",
        "startPluginSession",
    ),
    Claim(
        "docs/levee-api.md",
        "drift scan 从未注册（负断言）",
        "cmd/levee/cmd_drift.go",
        '"scan"',
        mode="absent",
    ),
    # --- second round: the anchors the roadmap already cites, made checkable ---
    Claim(
        "docs/product-roadmap.md",
        "window.max_concurrency 是 DSL 接受的字段（存在但无消费）",
        "internal/dsl/parser.go",
        "max_concurrency",
    ),
    Claim(
        "docs/product-roadmap.md",
        "runToPB 的 Label 改用 dsl.DisplayName（不再是整段源）",
        "internal/grpc/change_service_convert.go",
        "dsl.DisplayName",
    ),
    Claim(
        "docs/product-roadmap.md",
        "buildEngineServeOptions 是引擎 serve 选项的生产构造点",
        "cmd/levee/cmd_serve_chatops.go",  # PR #591 split: out of cmd_serve.go
        "buildEngineServeOptions",
    ),
    Claim(
        "docs/product-roadmap.md",
        "取库决策收敛到 openStoreFromConfig 一处",
        "cmd/levee/helpers.go",
        "openStoreFromConfig",
    ),
    Claim(
        "docs/product-roadmap.md",
        "窗口关闭以 ErrWindowClosed 作为 deliberate refusal 传出",
        "internal/dsl/window.go",
        "ErrWindowClosed",
    ),
    Claim(
        "docs/product-roadmap.md",
        "CheckWindowForPlan 有生产调用点（plan 期消费窗口）",
        "internal/wiring/calendar_gate.go",
        "CheckWindowForPlan",
    ),
    Claim(
        "docs/product-roadmap.md",
        "状态词表 owner 导出 StepStatusNames（供 docgen 生成 TS）",
        "internal/state/vocabulary.go",
        "StepStatusNames",
    ),
    Claim(
        "docs/product-roadmap.md",
        "集群接管时间线消费 TakeoverEventDTO",
        "web/src/views/ClusterView.vue",
        "TakeoverEventDTO",
    ),
    Claim(
        "docs/blocked-items.md",
        "插件破坏性动作声明已持久化（D-1b）",
        "internal/plugin/registry.go",
        "DestructiveActions",
    ),
    Claim(
        "docs/blocked-items.md",
        "运行期通道 upload 动词已落地（D-1c）",
        "internal/plugin/protocol.go",
        "upload",
    ),
    Claim(
        "docs/product-roadmap.md",
        "human 门禁的 quorum 字段在（MinApprovers / ExcludeInitiator）",
        "internal/verify/human_gate.go",
        "ExcludeInitiator",
    ),
    Claim(
        "docs/product-roadmap.md",
        "docgen 生成 web/src/types/vocabulary.ts",
        "internal/docgen/docgen.go",
        "vocabulary.ts",
    ),
    # --- third round: the negatives a whole-directory scope makes checkable ---
    # `levee delegate` / `levee rollback-all` were never implemented AND never
    # registered as not-done (docs/levee-api.md records both).  A file-level
    # check cannot hold this — the command, if ever written, lands in a NEW file
    # under cmd/levee — so these ride the directory scope and fail the moment
    # either string appears anywhere in the package.
    Claim(
        "docs/levee-api.md",
        "levee rollback-all 从未实现（整个 cmd/levee 无此命令）",
        "cmd/levee",
        '"rollback-all"',
        mode="absent",
    ),
    Claim(
        "docs/levee-api.md",
        "levee delegate 从未实现（整个 cmd/levee 无此命令）",
        "cmd/levee",
        '"delegate"',
        mode="absent",
    ),
    # Packages the roadmap records as retired.  `gone` catches a re-add, which
    # is the mirror of the class the ledger keeps paying for ("says removed,
    # still present" and "says present, already removed").
    Claim(
        "docs/product-roadmap.md",
        "internal/scheduler 整包退役（与 dispatch 职责重叠）",
        "internal/scheduler",
        "",
        mode="gone",
    ),
    Claim(
        "docs/product-roadmap.md",
        "internal/recommend/rag 整包退役（FNV-1a 伪向量）",
        "internal/recommend/rag",
        "",
        mode="gone",
    ),
    # A-3 (mobile push) + the G-2/G-5/D-1c landings.  These are the ledgers'
    # freshest "已就绪/已交付" sentences and exactly the kind that drifts: the
    # code moves and the sentence keeps reading as current.  Each keyword is a
    # symbol whose absence would mean the sentence is a lie.
    Claim(
        "docs/blocked-items.md",
        "A-3：审批创建即逐个通知审批人（推送触发点）",
        "internal/approval/mobile.go",
        "NotifyApprovalRequest",
    ),
    Claim(
        "docs/blocked-items.md",
        "A-3：serve 把推送接到审批创建那一刻",
        "cmd/levee/serve_build.go",  # PR #591 split: out of cmd_serve.go
        "wireServeMobileApprovalPush",
    ),
    Claim(
        "docs/blocked-items.md",
        "A-3：serve 从 push.json 构造 PushManager（与 CLI 同一条路）",
        "cmd/levee/cmd_push.go",
        "newPushRuntimeFromDataDir",
    ),
    Claim(
        "docs/blocked-items.md",
        "A-3：设备注册表落盘到 <dataDir>/push_devices.json",
        "internal/push/devices.go",
        "FileDeviceStore",
    ),
    Claim(
        "docs/blocked-items.md",
        "A-3：深链审批链路（approve/reject）已通",
        "internal/push/deeplink.go",
        "GenerateApprovalLink",
    ),
    Claim(
        "docs/blocked-items.md",
        "G-2：assignment 陈旧度按 store 时钟比较",
        "internal/state/store.go",
        "ClockReader",
    ),
    Claim(
        "docs/blocked-items.md",
        "G-5：RunEventStore 全行写走原子读-改-写",
        "internal/state/store.go",
        "RunStatusPrevReader",
    ),
    Claim(
        "docs/blocked-items.md",
        "D-1c：运行期通道插件支持 channel_types（一插件多类型）",
        "internal/plugin/registry.go",
        "ChannelTypes",
    ),
    # --- fourth round: the statements the 2026-11-13 full sweep found stale ---
    # Each of these was a sentence that read as current while the code had
    # moved: the audit gate said the command surface was "the next batch" after
    # the chain had landed, the module list omitted mysql, and the k8s design
    # baseline still described the pre-S2 world.  They are pinned here so the
    # next drift fails CI instead of surviving until a human re-reads the page.
    Claim(
        "docs/levee-api.md",
        "审核闸门已接进 plan 生成前预检（不是「下一批」）",
        "internal/wiring/plan.go",
        "reviewWorkflowSQL",
    ),
    Claim(
        "docs/levee-api.md",
        "执行器破坏性语句判定已落地（AST 主判，mysql/pg 共用同一分类器）",
        "internal/executor/sqlguard",
        "func RejectDestructive",
    ),
    Claim(
        "README.md",
        "mysql 执行模块已交付（query / pt_osc / replica_switch）",
        "internal/executor/modules/mysql/mysql.go",
        "replica_switch",
    ),
    Claim(
        "README.md",
        "SQL 审核楔子已落地（fail 退出码 1 的 verdict 面）",
        "internal/sqlreview/review.go",
        "SeverityFail",
    ),
    Claim(
        "README.md",
        "k8s 变更通道已作为运行期通道插件交付（S2）",
        "examples/plugins/k8s",
        "channel_types",
    ),
    # --- dbchange (from PR #370 fix) ---
    Claim(
        "docs/product-roadmap.md",
        "数据库变更发布单读模型已落地（dbchange）",
        "internal/dbchange",
        "func Collect",
    ),
)

# Airbag, same idea as MIN_ANCHORS: a floor near the current row count (43 of
# ~47) is a ratchet — dropping assertions is possible, but only on purpose.
MIN_CLAIMS = 38


class ScopeError(RuntimeError):
    """The scan could not be performed at all (distinct from "found problems")."""


def strip_fences(text: str) -> str:
    """Blank out fenced code blocks, keeping line numbers aligned."""
    out: list[str] = []
    in_fence = False
    for line in text.splitlines():
        if FENCE.match(line):
            in_fence = not in_fence
            out.append("")
            continue
        out.append("" if in_fence else line)
    return "\n".join(out)


def file_lines(path: Path) -> int:
    data = path.read_bytes()
    if not data:
        return 0
    return data.count(b"\n") + (0 if data.endswith(b"\n") else 1)


def scan_text(text: str, *, root: Path) -> list[str]:
    """Problems for one document's anchors ([] = every anchor still resolves)."""
    problems: list[str] = []
    for match in ANCHOR.finditer(strip_fences(text)):
        rel_path, start_s, end_s = match.group(1), match.group(2), match.group(3)
        start = int(start_s)
        end = int(end_s) if end_s else start
        target = root / rel_path
        if not target.is_file():
            problems.append(f"{match.group(0)}: no such file ({rel_path})")
            continue
        if end < start:
            problems.append(f"{match.group(0)}: range ends before it starts")
            continue
        total = file_lines(target)
        if end > total:
            problems.append(f"{match.group(0)}: line {end} is past EOF ({rel_path} has {total} lines)")
    return problems


def check_anchors(root: Path, docs: tuple[str, ...] = LIVE_DOCS) -> tuple[list[str], int]:
    """Liveness: Return (problems, anchors found). Raises ScopeError when it cannot scan."""
    problems: list[str] = []
    seen = 0
    for rel in docs:
        doc = root / rel
        if not doc.is_file():
            raise ScopeError(f"declared live doc is missing: {rel}")
        text = doc.read_text(encoding="utf-8")
        seen += len(ANCHOR.findall(strip_fences(text)))
        for problem in scan_text(text, root=root):
            problems.append(f"{rel}: {problem}")
    if seen < MIN_ANCHORS:
        problems.append(
            f"only {seen} anchors found across {len(docs)} live docs (floor is {MIN_ANCHORS}) — "
            "the scan has stopped seeing the references it exists to protect"
        )
    return problems, seen


MODES = ("present", "absent", "gone")


def scope_files(target: Path) -> list[Path]:
    """Files a keyword search runs over: a file is itself, a directory recurses.

    Directory scans skip `*_test.go`: a claim about what the product registers or
    exports must not be defeated — or satisfied — by a test fixture.  Name a
    test file explicitly as `path` if you mean to search one.
    """
    if target.is_file():
        return [target]
    return sorted(p for p in target.rglob("*") if p.is_file() and not p.name.endswith("_test.go"))


def check_claims(root: Path, claims: tuple[Claim, ...] = CLAIMS) -> tuple[list[str], int]:
    """Truth: Return (problems, claims checked). Raises ScopeError on a malformed row.

    Modes:
      present — `path` exists (file or directory) and its scope holds `keyword`.
      absent  — `path` exists and its scope does NOT hold `keyword`.
      gone    — `path` does NOT exist (a retired package, file or directory), and
                its parent directory does, so a typo in the last segment cannot
                pass silently.

    A row that names an unknown mode, a doc outside LIVE_DOCS, a directory scope
    with no files, or a `gone` path whose parent is missing is a declaration bug,
    not a code drift — a ScopeError (exit 2), so the reader fixes the table rather
    than the code.
    """
    problems: list[str] = []
    for claim in claims:
        if claim.mode not in MODES:
            raise ScopeError(f"claim mode must be one of {MODES}, got {claim.mode!r}: {claim.what}")
        if claim.ledger not in LIVE_DOCS:
            raise ScopeError(f"claim names a ledger outside LIVE_DOCS: {claim.ledger!r} ({claim.what})")
        target = root / claim.path

        if claim.mode == "gone":
            if target.exists():
                problems.append(
                    f"[claim] {claim.ledger}: {claim.what!r} — {claim.path} exists again "
                    "(the ledger records it as removed)"
                )
            elif not target.parent.is_dir():
                raise ScopeError(
                    f"gone-claim scope has no parent directory (likely a typo): {claim.path} ({claim.what})"
                )
            continue

        if not target.exists():
            problems.append(f"[claim] {claim.ledger}: {claim.what!r} — target missing: {claim.path}")
            continue
        files = scope_files(target)
        if not files:
            raise ScopeError(f"claim scope has no files (likely a wrong path): {claim.path} ({claim.what})")
        hits = [p for p in files if claim.keyword in p.read_text(encoding="utf-8", errors="replace")]

        if claim.mode == "present" and not hits:
            problems.append(
                f"[claim] {claim.ledger}: {claim.what!r} — {claim.path} no longer contains {claim.keyword!r}"
            )
        elif claim.mode == "absent" and hits:
            where = ", ".join(str(p.relative_to(root)) for p in hits[:3])
            problems.append(
                f"[claim] {claim.ledger}: {claim.what!r} — {claim.path} now contains {claim.keyword!r} "
                f"(in {where}), so the negative claim is stale"
            )
    if len(claims) < MIN_CLAIMS:
        problems.append(
            f"only {len(claims)} claims declared (floor is {MIN_CLAIMS}) — the claim table has stopped "
            "carrying the assertions it exists to protect"
        )
    return problems, len(claims)


def check(root: Path, docs: tuple[str, ...] = LIVE_DOCS) -> tuple[list[str], int]:
    """Both halves: (problems, anchors found). Raises ScopeError when it cannot scan."""
    anchor_problems, seen = check_anchors(root, docs)
    claim_problems, _ = check_claims(root)
    return anchor_problems + claim_problems, seen


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", default=".", help="repository root (default: cwd)")
    args = parser.parse_args(argv)

    root = Path(args.root).resolve()
    try:
        problems, seen = check(root)
    except ScopeError as exc:
        print(f"DOC ANCHOR CHECK COULD NOT RUN: {exc}", file=sys.stderr)
        return 2

    if problems:
        print(f"DOC ANCHOR CHECK FAILED: {len(problems)} dead anchor(s) out of {seen}", file=sys.stderr)
        for problem in problems:
            print(f"  {problem}", file=sys.stderr)
        return 1

    print(
        f"DOC ANCHOR CHECK PASSED: {seen} anchors across {len(LIVE_DOCS)} live docs still resolve; "
        f"{len(CLAIMS)} claims still hold"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

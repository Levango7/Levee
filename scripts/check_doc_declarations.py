#!/usr/bin/env python3
"""Fail-closed checks for declarations that `check_doc_anchors.py` cannot see.

The 2026-12-08 declaration audit ("the doc says A, the code does B") found two
drift classes that no gate owned:

1. Literal claims in operator-facing files OUTSIDE the anchors gate's live doc
   set — a `levee doctor` command that was never registered, `levee serve`
   documented as serving the embedded Web UI (only `levee web` imports
   internal/web), a web `--api` example pointing at the gRPC port.  Each fixed
   claim is pinned here as a present/absent literal so it cannot come back.

2. Hand-written counts in prose.  "20 条规则", "29 个动作", "19 条策略" were all
   true when audited and all unverifiable by CI: the code could grow a 21st
   rule and eight documents would keep saying 20.  Each claim below is matched
   against a count extracted from the machine source, and a source that yields
   suspiciously few identifiers fails too — an extraction pattern that silently
   stopped matching must not turn this into a gate that always passes.

Scope is declared, not discovered, for the same reason as the anchors gate:
dated snapshots and release notes are frozen records, so only the files named
below are read.  Editing a claim's wording means editing this gate in the same
commit; that coupling is deliberate.

Usage:
    python scripts/check_doc_declarations.py [--root .]
"""
from __future__ import annotations

import argparse
import re
import sys
from pathlib import Path
from typing import NamedTuple


class LiteralClaim(NamedTuple):
    path: str
    needle: str
    mode: str  # "present" | "absent"
    why: str


class CountSource(NamedTuple):
    name: str
    globs: tuple[str, ...]
    pattern: str
    minimum: int
    what: str


class CountClaim(NamedTuple):
    source: str
    path: str
    pattern: str
    what: str


LITERAL_CLAIMS: tuple[LiteralClaim, ...] = (
    LiteralClaim("docs/deployment.md", "`levee doctor`", "absent",
                 "the top-level doctor command does not exist; the checklist uses `levee system doctor`"),
    LiteralClaim("docs/platform-support-matrix.md", "`levee doctor`", "absent",
                 "the top-level doctor command does not exist"),
    LiteralClaim("deploy/README.md", "levee doctor", "absent",
                 "the top-level doctor command does not exist"),
    LiteralClaim("deploy/baremetal/install.sh", "levee doctor", "absent",
                 "the top-level doctor command does not exist"),
    LiteralClaim("deploy/lab/README.md", "levee doctor", "absent",
                 "the top-level doctor command does not exist"),
    LiteralClaim("deploy/lab/bootstrap.sh", "levee doctor", "absent",
                 "the top-level doctor command does not exist"),
    LiteralClaim("docs/deployment.md", "levee -c /etc/levee/config.yaml system doctor", "present",
                 "the installer puts the service config in /etc/levee; doctor must not probe ~/.levee instead"),
    LiteralClaim("docs/quickstart.md", "内嵌网关（推荐）", "absent",
                 "levee serve does not serve the embedded Web UI; only cmd_web.go imports internal/web"),
    LiteralClaim("docs/quickstart.md", "levee web --addr :8081 --api http://localhost:8080", "present",
                 "the Web UI example must proxy /api to the REST gateway on 8080, not to a gRPC port"),
    LiteralClaim("docs/cli-reference.md", "REST 网关 / Web UI 监听地址", "absent",
                 "--http-addr is the REST gateway only"),
    LiteralClaim("docs/cli-reference.md", "--api http://localhost:9090", "absent",
                 "9090 is the gRPC port; the web proxy needs the REST gateway"),
    LiteralClaim("cmd/levee/cmd_web.go", "--api http://localhost:9091", "absent",
                 "9091 is the agent port; the usage comment must name the REST gateway :8080"),
    LiteralClaim("deploy/lab/workflows/lab-cluster-takeover.yaml", "levee cluster_status", "absent",
                 "the registered command is `levee cluster status`"),
    LiteralClaim("docs/deployment.md", "audit-archive.jsonl", "present",
                 "the backup section must say the audit archive is NOT inside `levee backup`"),
    LiteralClaim("docs/cli-reference.md", "audit-archive.jsonl", "present",
                 "the backup chapter must say the audit archive is NOT inside `levee backup`"),
    LiteralClaim("web/index.html", "非云原生基础设施变更流水线引擎", "absent",
                 "the v1.5 positioning (2026-12-12) is an execution & rollback control plane, not a pipeline engine"),
    LiteralClaim("web/index.html", "面向生产高危变更的执行与回滚控制面", "present",
                 "the console's meta description must carry the v1.5 positioning"),
    LiteralClaim("web/src/App.vue", "变更治理控制台", "absent",
                 "governance is a built-in constraint in v1.5, not the first identity"),
    LiteralClaim("web/src/App.vue", "执行与回滚控制面", "present",
                 "the rail tagline must carry the v1.5 positioning"),
    LiteralClaim("web/src/views/LoginView.vue", "全流程治理台", "absent",
                 "the sign-in headline must not sell a governance platform (v1.5)"),
    LiteralClaim("web/src/views/LoginView.vue", "执行与回滚控制面", "present",
                 "the sign-in headline must carry the v1.5 positioning"),
    LiteralClaim("web/src/views/LoginView.vue", "变更能安全做完、失败能回滚、审计能自证", "present",
                 "the sign-in lede must carry the v1.5 external identity"),
    LiteralClaim("cmd/levee/root.go", "非云原生基础设施变更流水线引擎", "absent",
                 "`levee --help` must not carry the pre-v1.5 pipeline-engine identity"),
    LiteralClaim("cmd/levee/root.go", "面向非云原生基础设施的变更流水线引擎", "absent",
                 "`levee --help` must not carry the pre-v1.5 pipeline-engine identity"),
    LiteralClaim("cmd/levee/root.go", "面向生产高危变更的执行与回滚控制面", "present",
                 "`levee --help` must carry the v1.5 positioning (execution & rollback control plane)"),
    # --- offline baremetal drill + installer fixes (PR #618, 2026-12-18) ---
    # Both installer defects were found by the CI drill after real releases were
    # installed offline; the wording in deploy/README.md and the code must move
    # together or a future "cleanup" reintroduces a service that cannot boot.
    LiteralClaim("deploy/baremetal/install.sh", 'install -m 0640 -o root -g "$RUN_USER"', "present",
                 "config.yaml must be readable by the service user (User=levee), not 0640 root:root"),
    LiteralClaim("deploy/baremetal/install.sh", '"$DATA_DIR_FULL/data"', "present",
                 "the installer must create the data dir it later writes into data_dir"),
    LiteralClaim("deploy/baremetal/install.sh", "data_dir:\\).*#\\1 ${DATA_DIR}/data#", "present",
                 "the installed config must pin the absolute data_dir; the sample's ~ expands against the service account's home"),
    LiteralClaim("scripts/offline-baremetal-drill.sh", "--network none", "present",
                 "the drill only proves offline delivery if the container has no network"),
    LiteralClaim("scripts/offline-baremetal-drill.sh", "--cgroupns=host", "present",
                 "the systemd fixture only boots with the host cgroup namespace + rw cgroup mount"),
    LiteralClaim("scripts/offline-baremetal-drill.sh", "levee-kit-old", "present",
                 "the old release must be installed with its own config template, not today's sample"),
    LiteralClaim("deploy/baremetal/Dockerfile.acceptance", "--log-target=console", "present",
                 "PID 1 boot failures are only visible in docker logs with the console log target"),
    LiteralClaim("deploy/baremetal/Dockerfile.acceptance", "STOPSIGNAL SIGRTMIN+3", "present",
                 "systemd containers must stop on SIGRTMIN+3 or every run ends in a 90s kill timeout"),
    LiteralClaim("deploy/README.md", "--network none", "present",
                 "the documented drill entry must keep its offline promise visible to operators"),
    LiteralClaim("deploy/README.md", "offline-baremetal-drill.yml", "present",
                 "the acceptance entry point must stay discoverable from the deploy README"),
)

COUNT_SOURCES: tuple[CountSource, ...] = (
    CountSource(
        "sqlreview-rules",
        ("internal/sqlreview/*.go",),
        r'"(SR-\d{2})"',
        20,
        "SQL review rule IDs (SR-01..SR-20 today)",
    ),
    CountSource(
        "targetcap-actions",
        ("internal/targetcap/probe.go",),
        r'"([a-z]+\.[a-z_]+)"',
        29,
        "dotted action names the capabilities probe reports",
    ),
    CountSource(
        "k8s-policies",
        ("internal/k8spolicy/k8spolicy.go",),
        r'Policy\w+\s*=\s*"(k8s/[^"]+)"',
        19,
        "k8s policy ID constants",
    ),
)

COUNT_CLAIMS: tuple[CountClaim, ...] = (
    CountClaim("sqlreview-rules", "README.md", r"按 (\d+) 条自撰治理规则", "SQL rule count on the front door"),
    CountClaim("sqlreview-rules", "docs/product-positioning.md", r"按 (\d+) 条自撰治理规则", "SQL rule count in the positioning"),
    CountClaim("sqlreview-rules", "docs/product-positioning.md", r"`levee sqlreview`，(\d+) 条自撰规则", "SQL rule count in the positioning"),
    CountClaim("sqlreview-rules", "docs/quickstart.md", r"(\d+) 条规则（SR-01\.\.SR-20）", "SQL rule count in the quickstart"),
    CountClaim("sqlreview-rules", "docs/levee-api.md", r"(\d+) 条规则（SR-01\.\.SR-20）", "SQL rule count in the API reference"),
    CountClaim("sqlreview-rules", "docs/cli-reference.md", r"规则集（(\d+) 条，SR-01\.\.SR-20）", "SQL rule count in the CLI reference"),
    CountClaim("sqlreview-rules", "docs/cli-reference.md", r"规则层 (\d+) 条全部自撰", "SQL rule count in the CLI reference"),
    CountClaim("sqlreview-rules", "docs/demo-sql-review-chain.md", r"SR-01\.\.SR-20 共 (\d+) 条", "SQL rule count in the demo"),
    CountClaim("targetcap-actions", "docs/cli-reference.md", r"(\d+) 个动作的支持状态", "probed action count in the CLI reference"),
    CountClaim("targetcap-actions", "docs/compatibility-matrix.md", r"`actions`：(\d+) 个动作", "probed action count in the compatibility matrix"),
    CountClaim("k8s-policies", "docs/design-k8s-change-governance.md", r"\*\*(\d+) 条策略\*\*", "k8s policy count in the design doc"),
    CountClaim("k8s-policies", "docs/platform-support-matrix.md", r"纯函数门禁，(\d+) 条策略", "k8s policy count in the support matrix"),
)


def read_text(root: Path, rel: str, problems: list[str]) -> str | None:
    try:
        return (root / rel).read_text(encoding="utf-8")
    except OSError as exc:
        problems.append(f"{rel}: unreadable ({exc}) — a gate that cannot read its subject must not pass")
        return None


def check_literals(root: Path, claims: tuple[LiteralClaim, ...]) -> list[str]:
    problems: list[str] = []
    for claim in claims:
        if claim.mode not in ("present", "absent"):
            problems.append(f"{claim.path}: unknown literal mode {claim.mode!r}")
            continue
        text = read_text(root, claim.path, problems)
        if text is None:
            continue
        found = claim.needle in text
        if claim.mode == "present" and not found:
            problems.append(f"{claim.path}: expected {claim.needle!r} — {claim.why}")
        if claim.mode == "absent" and found:
            problems.append(f"{claim.path}: still contains {claim.needle!r} — {claim.why}")
    return problems


def source_paths(root: Path, source: CountSource, problems: list[str]) -> list[Path]:
    paths: list[Path] = []
    for pattern in source.globs:
        paths.extend(p for p in root.glob(pattern) if p.is_file() and not p.name.endswith("_test.go"))
    if not paths:
        problems.append(f"{source.name}: no files match {source.globs} — the source moved, so the count would be vacuous")
    return sorted(set(paths))


def count_identifiers(root: Path, source: CountSource, problems: list[str]) -> int:
    identifiers: set[str] = set()
    for path in source_paths(root, source, problems):
        text = read_text(root, str(path.relative_to(root)), problems)
        if text is None:
            continue
        identifiers.update(re.findall(source.pattern, text))
    if len(identifiers) < source.minimum:
        problems.append(
            f"{source.name}: only {len(identifiers)} identifiers matched (minimum {source.minimum}) — "
            f"the extraction pattern {source.pattern!r} is broken, not the docs"
        )
    return len(identifiers)


def check_counts(root: Path, sources: tuple[CountSource, ...],
                 claims: tuple[CountClaim, ...]) -> list[str]:
    problems: list[str] = []
    known = {source.name for source in sources}
    counts = {source.name: count_identifiers(root, source, problems) for source in sources}
    for claim in claims:
        if claim.source not in known:
            problems.append(f"{claim.path}: unknown count source {claim.source!r}")
            continue
        text = read_text(root, claim.path, problems)
        if text is None:
            continue
        match = re.search(claim.pattern, text)
        if not match:
            problems.append(
                f"{claim.path}: no count matches /{claim.pattern}/ ({claim.what}) — "
                "if the wording changed, update the doc and this gate in the same commit"
            )
            continue
        declared = int(match.group(1))
        actual = counts[claim.source]
        if declared != actual:
            problems.append(f"{claim.path}: declares {declared}, but {claim.source} has {actual} ({claim.what})")
    return problems


def run(root: Path) -> list[str]:
    return check_literals(root, LITERAL_CLAIMS) + check_counts(root, COUNT_SOURCES, COUNT_CLAIMS)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", default=".")
    args = parser.parse_args(argv)
    problems = run(Path(args.root))
    for problem in problems:
        print("DECLARATION CHECK FAILED:", problem)
    if problems:
        return 1
    print(
        "DECLARATION CHECK PASSED: "
        f"{len(LITERAL_CLAIMS)} literal claims, "
        f"{len(COUNT_CLAIMS)} count claims against {len(COUNT_SOURCES)} machine sources"
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())

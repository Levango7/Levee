#!/usr/bin/env python3
"""Scope-freeze guard for ADR-011 (the database wedge positioning).

ADR-011 §2.4 froze new product surface outside the MySQL/PostgreSQL wedge:
new AI-governance features, new cross-asset channels, further platformization
of cluster/tenant/plugins, new drift/calendar/ChatOps/mobile interactions and
big console redesigns. Maintenance, security and hardening fixes stay allowed,
but touching a frozen area needs an explicit acknowledgement from the product
owner (the PR label `scope-freeze-approved`).

This script turns that policy into a path-based review speed bump:

    python3 scripts/check_scope_freeze.py --base origin/master
    python3 scripts/check_scope_freeze.py --files-from changed.txt --advisory
    python3 scripts/check_scope_freeze.py --labels "scope-freeze-approved" --base origin/master

Exit codes: 0 = no frozen path touched, or acknowledged/advisory/report-only;
1 = frozen path touched without the approval label; 2 = the check could not
run (bad git ref, missing file, ...). The mapping is an index, not the policy:
see docs/scope-freeze.md for the authoritative description and its limits.
"""

from __future__ import annotations

import argparse
import os
import re
import subprocess
import sys

FREEZE_LABEL = "scope-freeze-approved"

# (id, human title from ADR-011 §2.4, tuple of repository-relative prefixes)
FROZEN_AREAS = [
    (
        "ai-governance",
        "new AI-governance features",
        ("internal/agent/", "internal/agentboard/", "internal/conversation/"),
    ),
    (
        "cross-asset",
        "new cross-asset channels (outside MySQL/PostgreSQL)",
        (
            "internal/channel/",
            "internal/executor/modules/file/",
            "internal/executor/modules/pkg/",
            "internal/executor/modules/shell/",
            "internal/executor/modules/svc/",
            "internal/executor/modules/user/",
        ),
    ),
    (
        "platformization",
        "further cluster / multi-tenant / plugin platformization",
        (
            "internal/cluster/",
            "internal/dispatch/",
            "internal/takeover/",
            "internal/tenant/",
            "internal/plugin/",
        ),
    ),
    (
        "frozen-interactions",
        "new drift / calendar / ChatOps / mobile interactions",
        (
            "internal/drift/",
            "internal/calendar/",
            "internal/chatops/",
            "internal/push/",
            "internal/notify/",
        ),
    ),
    (
        "console-redesign",
        "big console redesign",
        ("web/", "internal/web/"),
    ),
]


# Paths inside a frozen area that are test / fixture material rather than the
# frozen product surface. docs/scope-freeze.md §2 already says tests need no
# extra approval; without these exemptions every mount spec or visual-baseline
# refresh under web/ demanded the owner label, hollowing the freeze out.
AREA_EXEMPT_PATTERNS = {
    "console-redesign": (
        re.compile(r"^web/src/test/"),
        re.compile(r"^web/.*\.(spec|test)\.(ts|tsx|js|mjs)$"),
        re.compile(r"^web/visual-baseline/"),
        re.compile(r"^web/scripts/"),
        re.compile(r"^web/\.browser-shots/"),
    ),
}


def _normalise(path: str) -> str:
    p = path.strip().replace("\\", "/")
    while p.startswith("./"):
        p = p[2:]
    return p.lstrip("/")


def classify(path: str) -> str | None:
    """Return the frozen-area id for a repository-relative path, or None.

    Test/fixture-only paths under a frozen area (AREA_EXEMPT_PATTERNS) do not
    change the frozen product surface and are classified as not frozen.
    """
    p = _normalise(path)
    for area_id, _title, prefixes in FROZEN_AREAS:
        if any(p.startswith(prefix) for prefix in prefixes):
            if any(pattern.search(p) for pattern in AREA_EXEMPT_PATTERNS.get(area_id, ())):
                return None
            return area_id
    return None


def frozen_by_area(paths) -> dict[str, list[str]]:
    """Group the paths that fall in a frozen area, keyed by area id."""
    grouped: dict[str, list[str]] = {}
    for path in paths:
        area = classify(path)
        if area is not None:
            grouped.setdefault(area, []).append(_normalise(path))
    return grouped


def parse_labels(text: str) -> set[str]:
    """Accept comma/newline-separated labels (as joined by a CI expression)."""
    return {part.strip() for part in text.replace("\n", ",").split(",") if part.strip()}


def _git_changed_files(repo: str, base: str, head: str) -> list[str]:
    # Three-dot diff: only what the head branch added since its merge-base with
    # base. The CI checkout needs full history (fetch-depth 0) for the merge
    # base to exist; see .github/workflows/ci.yml delivery job.
    proc = subprocess.run(
        ["git", "-C", repo, "diff", "--name-only", "--diff-filter=ACMR", f"{base}...{head}"],
        capture_output=True,
        text=True,
    )
    if proc.returncode != 0:
        raise RuntimeError(proc.stderr.strip() or f"git diff {base}...{head} failed")
    return [line.strip() for line in proc.stdout.splitlines() if line.strip()]


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="Report changes under ADR-011 frozen surfaces (path-based guard)."
    )
    parser.add_argument("--base", default="origin/master", help="base revision (default: origin/master)")
    parser.add_argument("--head", default="HEAD", help="head revision (default: HEAD)")
    parser.add_argument("--repo", default=".", help="git repository (default: .)")
    parser.add_argument(
        "--files-from",
        help="read changed paths from a file (one per line; '-' for stdin) instead of git diff",
    )
    parser.add_argument(
        "--labels",
        default=None,
        help="comma-separated PR labels (default: $PR_LABELS); %s acknowledges frozen touches"
        % FREEZE_LABEL,
    )
    parser.add_argument(
        "--advisory", action="store_true", help="report frozen touches but exit 0 (local pre-check)"
    )
    parser.add_argument("--list", action="store_true", help="print the frozen-area mapping and exit")
    args = parser.parse_args(argv)

    if args.list:
        print("ADR-011 frozen surfaces (path-based index; see docs/scope-freeze.md):")
        for area_id, title, prefixes in FROZEN_AREAS:
            print(f"  {area_id:<20} {title}")
            for prefix in prefixes:
                print(f"      {prefix}")
        return 0

    try:
        if args.files_from:
            if args.files_from == "-":
                raw = sys.stdin.read()
            else:
                with open(args.files_from, encoding="utf-8") as fh:
                    raw = fh.read()
            changed = [line.strip() for line in raw.splitlines() if line.strip()]
        else:
            changed = _git_changed_files(args.repo, args.base, args.head)
    except (OSError, RuntimeError) as exc:
        print(f"SCOPE FREEZE CHECK ERROR: {exc}", file=sys.stderr)
        return 2

    grouped = frozen_by_area(changed)
    if not grouped:
        print(
            "SCOPE FREEZE CHECK PASSED: no changed path is in an ADR-011 frozen surface "
            f"({len(changed)} paths inspected)."
        )
        return 0

    total = sum(len(files) for files in grouped.values())
    titles = {area_id: title for area_id, title, _prefixes in FROZEN_AREAS}
    print(f"SCOPE FREEZE: {total} changed path(s) in {len(grouped)} ADR-011 frozen surface(s):")
    for area_id in [a[0] for a in FROZEN_AREAS]:
        files = grouped.get(area_id)
        if not files:
            continue
        print(f"  [{area_id}] {titles[area_id]} — {len(files)} file(s)")
        for path in files[:8]:
            print(f"      {path}")
        if len(files) > 8:
            print(f"      ... {len(files) - 8} more")

    labels = parse_labels(args.labels if args.labels is not None else os.environ.get("PR_LABELS", ""))
    if FREEZE_LABEL in labels:
        print(
            f"SCOPE FREEZE ACKNOWLEDGED: label {FREEZE_LABEL} present. The product owner has "
            "confirmed this touch is maintenance/security/hardening or an explicitly approved "
            "exception (new features still need the written exception in the PR)."
        )
        return 0

    print(
        "SCOPE FREEZE: ADR-011 §2.4 allows maintenance/security/hardening fixes on frozen "
        "surfaces, but the touch must be acknowledged by the product owner. Add the PR label "
        f"`{FREEZE_LABEL}` (or pass --labels) after that approval; new features are not "
        "approved by this label and need a written exception explaining how they serve the "
        "database wedge. See docs/scope-freeze.md.",
        file=sys.stderr,
    )
    return 0 if args.advisory else 1


if __name__ == "__main__":
    sys.exit(main())

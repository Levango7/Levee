#!/usr/bin/env python3
"""Fail-closed ADR numbering gate for docs/adr/.

Why this exists: ADR numbers are the stable handles reviewers and release notes
cite, and ordinary review did not stop two collisions in December 2026:
ADR-012 was used by both the incremental-audit-sealing record and the
pg-undo column-type refusal, and ADR-013 by both the audit-archive lifecycle
policy and the pg-undo rename/function refusal. Each was found only by a human
reading the directory later.

This gate enforces four invariants:
  1. every ADR markdown file is named ADR-NNN-lowercase-slug.md;
  2. no two ADR files carry the same NNN;
  3. each file's first line is an H1 `# ADR-NNN: ...` / `# ADR-NNN：...`;
  4. the filename NNN and the title NNN are identical.

It deliberately does not enforce contiguous numbering: a retired or withdrawn
ADR number must not be reused, so gaps are legal.

Exit codes follow the sibling checks: 0 clean, 1 problems found, 2 the check
itself could not run (missing directory or no ADR files).

Usage:
    python scripts/check_adr_numbering.py [--root .]
"""

from __future__ import annotations

import argparse
import re
import sys
from pathlib import Path

ADR_DIR = "docs/adr"
# Lowercase kebab-case keeps filenames stable across case-sensitive checkouts
# and matches every existing ADR. Numbers are exactly three digits (ADR-001);
# four-digit numbers fail loudly instead of sorting inconsistently.
FILENAME_RE = re.compile(r"^ADR-(\d{3})-[a-z0-9]+(?:-[a-z0-9]+)*\.md$")
TITLE_RE = re.compile(r"^#\s+ADR-(\d{3})\s*[:：]")


class ScopeError(RuntimeError):
    """The check could not run at all (distinct from found problems)."""


def check(root: Path) -> tuple[list[str], list[str]]:
    """Return (problems, sorted ADR numbers). Raises ScopeError."""
    adr_dir = root / ADR_DIR
    if not adr_dir.is_dir():
        raise ScopeError(f"missing ADR directory: {ADR_DIR}")
    paths = sorted(
        p
        for p in adr_dir.iterdir()
        if p.is_file() and p.name.startswith("ADR-") and p.suffix == ".md"
    )
    if not paths:
        raise ScopeError(f"no ADR-*.md files found under {ADR_DIR}")

    problems: list[str] = []
    by_number: dict[str, list[str]] = {}
    for path in paths:
        rel = path.relative_to(root).as_posix()
        match = FILENAME_RE.match(path.name)
        if not match:
            problems.append(
                f"{rel}: filename must match ADR-NNN-lowercase-slug.md"
            )
            continue
        number = match.group(1)
        by_number.setdefault(number, []).append(path.name)

        first_line = ""
        try:
            first_line = path.read_text(encoding="utf-8").splitlines()[0]
        except (OSError, UnicodeDecodeError, IndexError) as exc:
            problems.append(f"{rel}: cannot read first line: {exc}")
            continue
        title = TITLE_RE.match(first_line)
        if not title:
            problems.append(
                f"{rel}: first line must be '# ADR-{number}: <title>' or '# ADR-{number}：<title>'"
            )
        elif title.group(1) != number:
            problems.append(
                f"{rel}: filename number ADR-{number} disagrees with title ADR-{title.group(1)}"
            )

    for number, names in sorted(by_number.items()):
        if len(names) > 1:
            problems.append(f"duplicate ADR-{number}: " + ", ".join(names))

    return problems, sorted(by_number)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="Fail-closed ADR numbering check (unique numbers, filename/title agreement)."
    )
    parser.add_argument("--root", default=".", help="repository root (default: .)")
    args = parser.parse_args(argv)

    try:
        problems, numbers = check(Path(args.root))
    except ScopeError as exc:
        print(f"ADR NUMBERING CHECK ERROR: {exc}", file=sys.stderr)
        return 2

    if problems:
        print("ADR NUMBERING CHECK FAILED:", file=sys.stderr)
        for problem in problems:
            print(f"  - {problem}", file=sys.stderr)
        return 1

    span = f"ADR-{numbers[0]}..ADR-{numbers[-1]}" if numbers else "none"
    print(
        f"ADR NUMBERING CHECK PASSED: {len(numbers)} ADR files, "
        f"numbers unique ({span})"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

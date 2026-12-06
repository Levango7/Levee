"""Fail-closed check for relative links in the repository's Markdown.

Why this exists: ``docs/levee-design.md`` carried
``[`docs/leveelang-spec.md` 审批级别表](docs/leveelang-spec.md)`` from inside
``docs/``.  GitHub resolves that against the file's own directory, so the link
became ``docs/docs/leveelang-spec.md`` — a 404 for every reader.  Nothing in CI
opened the Markdown files, so no gate could see it.

Scope is every Markdown file in the checkout (``README.md``, ``docs/**``,
release notes included).  This differs from the ``path:line`` anchors in
``check_doc_anchors.py``, which deliberately skip frozen snapshots: an anchor
into code may rot by design, but a Markdown link is navigation — a dead one is
broken for the reader no matter when the sentence was written.  Fenced code
blocks are illustrations, not links, so they are skipped.

The existence check is case-sensitive even on Windows/macOS checkouts.  CI runs
on Linux, where ``Docs/Foo.md`` and ``docs/foo.md`` are different paths; a green
local run has to mean a green CI run.
"""

import os
import re
import tempfile
import unittest
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent

# Inline links and images: [text](target) / ![alt](target).  The target may be
# wrapped in angle brackets when it contains spaces.
LINK_RE = re.compile(r"!?\[[^\]]*\]\(\s*(<[^>]*>|[^)\s]+)")
FENCE_RE = re.compile(r"^\s*(```|~~~)")


def strip_fenced_blocks(text: str) -> str:
    """Blank out fenced code blocks so samples inside them are not links."""
    out = []
    fence = None
    for line in text.splitlines():
        match = FENCE_RE.match(line)
        if match:
            marker = match.group(1)
            if fence is None:
                fence = marker
            elif fence == marker:
                fence = None
            out.append("")
            continue
        out.append("" if fence else line)
    return "\n".join(out)


def _exists_case_sensitive(root: Path, path: Path) -> bool:
    """True only if every path component matches the on-disk spelling."""
    path = Path(os.path.normpath(str(path)))
    try:
        rel = path.relative_to(root)
    except ValueError:
        return path.exists()
    current = root
    for part in rel.parts:
        if part in ("", "."):
            continue
        try:
            entries = {entry.name for entry in current.iterdir()}
        except OSError:
            return False
        if part not in entries:
            return False
        current = current / part
    return True


def _markdown_files(root: Path):
    for path in root.rglob("*.md"):
        rel = path.relative_to(root)
        if any(part in {".git", "node_modules", "vendor"} for part in rel.parts):
            continue
        yield path


def check(root: Path = REPO):
    """Return (problems, links_checked) for every relative link under *root*."""
    problems = []
    checked = 0
    for path in _markdown_files(root):
        text = strip_fenced_blocks(path.read_text(encoding="utf-8", errors="replace"))
        for lineno, line in enumerate(text.splitlines(), 1):
            for match in LINK_RE.finditer(line):
                target = match.group(1)
                if target.startswith(("http://", "https://", "mailto:", "#")):
                    continue
                if target.startswith("<") and target.endswith(">"):
                    target = target[1:-1]
                target = target.split("#", 1)[0]
                if not target:
                    continue
                checked += 1
                if target.startswith("/"):
                    resolved = root / target.lstrip("/")
                else:
                    resolved = path.parent / target
                if not _exists_case_sensitive(root, resolved):
                    problems.append(f"{path.relative_to(root).as_posix()}:{lineno}: {target}")
    return problems, checked


class RepositoryLinksTest(unittest.TestCase):
    def test_every_relative_link_resolves(self):
        problems, checked = check(REPO)
        self.assertEqual([], problems, "Markdown 里有指向不存在目标的相对链接")
        self.assertGreater(checked, 0, "一个相对链接都没扫到——判据已空转")


class DetectorSeesDamageTest(unittest.TestCase):
    def test_broken_link_is_flagged(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "docs").mkdir()
            (root / "docs" / "a.md").write_text("[x](docs/b.md)\n", encoding="utf-8")
            problems, checked = check(root)
            self.assertEqual(1, checked)
            self.assertEqual(1, len(problems))
            self.assertIn("docs/a.md:1", problems[0])

    def test_live_link_is_not_flagged(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "docs").mkdir()
            (root / "docs" / "a.md").write_text("[x](b.md)\n", encoding="utf-8")
            (root / "docs" / "b.md").write_text("# b\n", encoding="utf-8")
            problems, checked = check(root)
            self.assertEqual([], problems)
            self.assertEqual(1, checked)

    def test_case_mismatch_is_flagged(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "docs").mkdir()
            (root / "docs" / "a.md").write_text("[x](B.md)\n", encoding="utf-8")
            (root / "docs" / "b.md").write_text("# b\n", encoding="utf-8")
            problems, checked = check(root)
            self.assertEqual(1, checked)
            self.assertEqual(1, len(problems))

    def test_fenced_sample_is_ignored(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "docs").mkdir()
            (root / "docs" / "a.md").write_text(
                "```markdown\n[x](missing.md)\n```\n", encoding="utf-8"
            )
            problems, checked = check(root)
            self.assertEqual([], problems)
            self.assertEqual(0, checked)


if __name__ == "__main__":
    unittest.main()

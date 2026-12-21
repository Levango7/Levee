"""Guards for scripts/check_adr_numbering.py.

The checker exists because ADR-012 and ADR-013 each collided in Dec 2026 while
every existing gate stayed green. These tests pin both halves: the real
directory passes, and synthetic duplicates / malformed names / title mismatches
are actually caught. The detector tests run against temporary roots so they
cannot quietly pass by reading the real tree twice.
"""

from __future__ import annotations

import importlib.util
import re
import tempfile
import unittest
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
SCRIPT = REPO / "scripts" / "check_adr_numbering.py"
CI_WF = REPO / ".github" / "workflows" / "ci.yml"
SUITE_NAME = "test_check_adr_numbering"


def _load():
    spec = importlib.util.spec_from_file_location("check_adr_numbering", SCRIPT)
    assert spec and spec.loader
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _write_adr(root: Path, filename: str, title: str) -> None:
    adr_dir = root / "docs" / "adr"
    adr_dir.mkdir(parents=True, exist_ok=True)
    (adr_dir / filename).write_text(f"# {title}\n\nbody\n", encoding="utf-8")


class RealRepositoryAdrTest(unittest.TestCase):
    def test_repository_adr_numbers_are_unique_and_well_formed(self):
        module = _load()
        problems, numbers = module.check(REPO)
        self.assertEqual([], problems)
        # Airbag: the real tree carries ADR-001..ADR-016 today; an empty scan
        # must not pass as "no duplicates".
        self.assertGreaterEqual(len(numbers), 16)

    def test_gate_is_wired_into_ci_and_named_in_the_suite_roster(self):
        ci = CI_WF.read_text(encoding="utf-8").replace("\r\n", "\n")
        self.assertIn("scripts/check_adr_numbering.py", ci)
        match = re.search(r"for suite in (.+?); do", ci, re.MULTILINE)
        self.assertIsNotNone(match, "release-gate no longer has a named-suite list")
        self.assertIn(SUITE_NAME, match.group(1).split(),
                      "add this suite to the release-gate named-suite list in ci.yml")


class DetectorSeesDamageTest(unittest.TestCase):
    def setUp(self):
        self.module = _load()
        self._tmp = tempfile.TemporaryDirectory()
        self.root = Path(self._tmp.name)

    def tearDown(self):
        self._tmp.cleanup()

    def test_clean_fixture_passes_and_ignores_non_adr_docs(self):
        _write_adr(self.root, "ADR-001-first.md", "ADR-001: first")
        _write_adr(self.root, "ADR-002-second.md", "ADR-002：second")
        (self.root / "docs" / "adr" / "README.md").write_text("notes\n", encoding="utf-8")
        problems, numbers = self.module.check(self.root)
        self.assertEqual([], problems)
        self.assertEqual(["001", "002"], numbers)

    def test_duplicate_number_is_flagged_with_both_filenames(self):
        _write_adr(self.root, "ADR-012-audit-sealing.md", "ADR-012: audit sealing")
        _write_adr(self.root, "ADR-012-pg-undo-refusal.md", "ADR-012：pg undo refusal")
        problems, _ = self.module.check(self.root)
        self.assertEqual(1, len(problems))
        self.assertIn("duplicate ADR-012", problems[0])
        self.assertIn("ADR-012-audit-sealing.md", problems[0])
        self.assertIn("ADR-012-pg-undo-refusal.md", problems[0])

    def test_title_number_mismatch_is_flagged(self):
        _write_adr(self.root, "ADR-014-renamed.md", "ADR-013: stale title")
        problems, _ = self.module.check(self.root)
        self.assertTrue(any("disagrees with title ADR-013" in p for p in problems), problems)

    def test_malformed_filename_is_flagged(self):
        _write_adr(self.root, "ADR-12-short-number.md", "ADR-012: short number")
        problems, _ = self.module.check(self.root)
        self.assertTrue(any("filename must match ADR-NNN-lowercase-slug.md" in p for p in problems), problems)

    def test_missing_title_prefix_is_flagged(self):
        _write_adr(self.root, "ADR-003-no-prefix.md", "Just a heading")
        problems, _ = self.module.check(self.root)
        self.assertTrue(any("first line must be" in p for p in problems), problems)

    def test_missing_directory_raises_scope_error(self):
        with self.assertRaises(self.module.ScopeError):
            self.module.check(self.root)

    def test_empty_directory_raises_scope_error(self):
        (self.root / "docs" / "adr").mkdir(parents=True)
        with self.assertRaises(self.module.ScopeError):
            self.module.check(self.root)


if __name__ == "__main__":
    unittest.main()

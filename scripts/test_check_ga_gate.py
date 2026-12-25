"""Guards for scripts/check_ga_gate.py.

The GA gate keeps two worlds apart on purpose: repo-side
preconditions (machine checkable) and external evidence (a human
signs it). These tests pin that boundary — the pure validators
run offline, and the real-repo run must FAIL CLOSED because the
newest tag is a prerelease and no evidence is declared.
"""
from __future__ import annotations

import contextlib
import io
import json
import sys
import tempfile
import unittest
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(REPO / "scripts"))

import check_ga_gate  # noqa: E402


def _load() -> object:
    return check_ga_gate


class NewestTagTest(unittest.TestCase):
    def test_ga_tag_wins_over_rc_of_same_version(self) -> None:
        tags = ["v1.26.1", "v1.27.0-rc.1", "v1.27.0-rc.5", "v1.27.0"]
        self.assertEqual(check_ga_gate.newest_tag(tags), "v1.27.0")

    def test_rc_ordering(self) -> None:
        tags = ["v1.27.0-rc.2", "v1.27.0-rc.5", "v1.27.0-rc.1"]
        self.assertEqual(check_ga_gate.newest_tag(tags), "v1.27.0-rc.5")

    def test_empty_is_empty(self) -> None:
        self.assertEqual(check_ga_gate.newest_tag([]), "")

    def test_non_semver_tags_ignored(self) -> None:
        self.assertEqual(check_ga_gate.newest_tag(["v1.27.0", "experiment"]), "v1.27.0")


class ChangelogSectionTest(unittest.TestCase):
    def test_cut_section_passes(self) -> None:
        text = (
            "## [Unreleased]\n\n## [v1.27.0] - 2026-12-26\n\n> **发布状态：GA。**\n\n### 修复\n- x\n"
        )
        self.assertTrue(check_ga_gate.changelog_section_cut(text, "v1.27.0"))

    def test_missing_section_fails(self) -> None:
        self.assertFalse(check_ga_gate.changelog_section_cut("## [v1.26.1]\n", "v1.27.0"))

    def test_pending_marker_fails(self) -> None:
        text = "## [v1.27.0]\n\n> **发布状态：未切版。**\n"
        self.assertFalse(check_ga_gate.changelog_section_cut(text, "v1.27.0"))


class EvidenceValidationTest(unittest.TestCase):
    def _valid(self) -> dict:
        return {
            "schema": "levee-ga-evidence/v1",
            "ga_decision_owner": "Levango7",
            "items": [
                {"id": "A-4", "status": "closed", "evidence": "docs/platform-support-matrix.md §1", "closed_at": "2026-12-26"},
                {"id": "A-5", "status": "closed", "evidence": "docs/soak-report.md", "closed_at": "2026-12-26"},
                {"id": "D-2", "status": "closed", "evidence": "deploy/lab/DEMOS.md", "closed_at": "2026-12-26"},
                {"id": "PILOT", "status": "closed", "evidence": "docs/pilot/scorecards/", "closed_at": "2026-12-26"},
            ],
        }

    def test_valid_evidence_passes(self) -> None:
        self.assertEqual(check_ga_gate.validate_evidence(self._valid()), [])

    def test_missing_item_fails_closed(self) -> None:
        data = self._valid()
        data["items"] = [item for item in data["items"] if item["id"] != "A-5"]
        blockers = check_ga_gate.validate_evidence(data)
        self.assertTrue(any("A-5" in message for message in blockers))

    def test_open_item_fails(self) -> None:
        data = self._valid()
        data["items"][0]["status"] = "open"
        blockers = check_ga_gate.validate_evidence(data)
        self.assertTrue(any("A-4" in message and "not closed" in message for message in blockers))

    def test_missing_owner_fails(self) -> None:
        data = self._valid()
        data["ga_decision_owner"] = ""
        blockers = check_ga_gate.validate_evidence(data)
        self.assertTrue(any("ga_decision_owner" in message for message in blockers))

    def test_wrong_schema_fails(self) -> None:
        data = self._valid()
        data["schema"] = "levee-ga-evidence/v2"
        self.assertTrue(check_ga_gate.validate_evidence(data))

    def test_item_without_evidence_pointer_fails(self) -> None:
        data = self._valid()
        data["items"][1]["evidence"] = ""
        blockers = check_ga_gate.validate_evidence(data)
        self.assertTrue(any("A-5" in message for message in blockers))


class RealRepositoryGateTest(unittest.TestCase):
    """The real repo must NOT pass the GA gate today.

    newest tag is a prerelease (rc) and no external evidence is
    declared — the gate must fail closed, and it must say why.
    """

    def test_real_repo_fails_closed(self) -> None:
        stdout = io.StringIO()
        stderr = io.StringIO()
        with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            code = check_ga_gate.main([])
        self.assertEqual(code, 1, stderr.getvalue())
        combined = stdout.getvalue() + stderr.getvalue()
        self.assertIn("GA GATE FAILED", combined)
        # The exact blocker set depends on live GitHub state (the newest
        # release may or may not be reachable from this runner), so pin the
        # fail-closed verdict, not the wording.
        self.assertIn("is not GA-ready", combined)
        self.assertIn("external evidence declaration missing", combined)


if __name__ == "__main__":
    unittest.main()

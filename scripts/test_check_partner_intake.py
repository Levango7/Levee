"""Guards for scripts/check_partner_intake.py.

Each test damages one onboarding condition and asserts the checker names the
blocker. The satisfied fixture is the documented example, so a rule cannot be
added in code while the example silently stays valid.
"""

import copy
import importlib.util
import json
from pathlib import Path
import unittest

REPO = Path(__file__).resolve().parent.parent
EXAMPLE = REPO / "docs" / "pilot" / "partner-intake.example.json"


def _load(name: str, path: Path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)  # type: ignore[union-attr]
    return module


checker = _load("check_partner_intake", REPO / "scripts" / "check_partner_intake.py")


def fixture() -> dict:
    return copy.deepcopy(json.loads(EXAMPLE.read_text(encoding="utf-8")))


class PartnerIntakeTests(unittest.TestCase):
    def test_example_is_ready(self) -> None:
        verdict = checker.validate(fixture())
        self.assertTrue(verdict["ready"], verdict)
        self.assertEqual([], verdict["blockers"])
        self.assertEqual(100, verdict["fit_score"])

    def test_production_environment_is_blocked(self) -> None:
        payload = fixture()
        payload["scenario"]["environment"] = "production"
        verdict = checker.validate(payload)
        self.assertFalse(verdict["ready"])
        self.assertTrue(any("production" in item for item in verdict["blockers"]))

    def test_raw_dsn_is_blocked(self) -> None:
        payload = fixture()
        payload["security"]["dsn_secret_reference"] = "root:password@tcp(127.0.0.1:3306)/orders"
        verdict = checker.validate(payload)
        self.assertFalse(verdict["ready"])
        self.assertTrue(any("raw DSN" in item for item in verdict["blockers"]))

    def test_raw_secret_outside_dsn_field_is_blocked(self) -> None:
        payload = fixture()
        payload["scenario"]["description"] += " connect via mysql://root:secret@db/orders"
        verdict = checker.validate(payload)
        self.assertFalse(verdict["ready"])
        self.assertTrue(any("raw connection material" in item for item in verdict["blockers"]))

    def test_dba_cannot_be_sole_approver(self) -> None:
        payload = fixture()
        payload["roles"]["approver"] = payload["roles"]["dba"]
        verdict = checker.validate(payload)
        self.assertFalse(verdict["ready"])
        self.assertTrue(any("sole approver" in item for item in verdict["blockers"]))

    def test_rollback_detail_is_required(self) -> None:
        payload = fixture()
        payload["scenario"]["rollback_strategy_detail"] = "rollback"
        verdict = checker.validate(payload)
        self.assertFalse(verdict["ready"])
        self.assertTrue(any("rollback_strategy_detail" in item for item in verdict["blockers"]))

    def test_missing_commitment_is_blocked(self) -> None:
        payload = fixture()
        payload["commitments"]["two_feedback_sessions"] = False
        verdict = checker.validate(payload)
        self.assertFalse(verdict["ready"])
        self.assertTrue(any("two_feedback_sessions" in item for item in verdict["blockers"]))

    def test_outside_icp_is_warning_not_blocker(self) -> None:
        payload = fixture()
        payload["partner"]["headcount"] = 20
        verdict = checker.validate(payload)
        self.assertTrue(verdict["ready"], verdict)
        self.assertTrue(any("headcount" in item for item in verdict["warnings"]))

    def test_non_object_is_blocked(self) -> None:
        verdict = checker.validate([])
        self.assertFalse(verdict["ready"])
        self.assertEqual(0, verdict["fit_score"])


if __name__ == "__main__":
    unittest.main()

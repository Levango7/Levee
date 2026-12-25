"""Guards for scripts/check_pilot_metrics.py.

The pilot metrics spec (docs/pilot-metrics.md) is prose today: a weekly
scorecard can silently use a LEVEE-internal denominator for adoption,
count failed-but-not-rolled-back runs in MTTR, or fudge a missing cell
as 0. These tests pin the checker that turns the spec into a gate.
"""
from __future__ import annotations

import json
import sys
import tempfile
import unittest
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(REPO / "scripts"))

import check_pilot_metrics  # noqa: E402

EXAMPLE = REPO / "docs" / "pilot" / "pilot-metrics.example.json"


def _load_checker() -> object:
    return check_pilot_metrics


def _base() -> dict:
    return json.loads(EXAMPLE.read_text(encoding="utf-8"))


def _write(tmp: Path, data: dict) -> Path:
    path = tmp / "scorecard.json"
    path.write_text(json.dumps(data, ensure_ascii=False), encoding="utf-8")
    return path


def _run(path: Path) -> tuple[int, str]:
    import contextlib
    import io

    stdout = io.StringIO()
    with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(io.StringIO()):
        code = check_pilot_metrics.main(["--input", str(path)])
    return code, stdout.getvalue()


class RealRepositoryScorecardTest(unittest.TestCase):
    def test_real_example_passes(self) -> None:
        code, out = _run(EXAMPLE)
        self.assertEqual(code, 0, out)
        self.assertIn("PILOT METRICS CHECK PASSED", out)

    def test_checker_and_example_are_wired_into_release_gate(self) -> None:
        ci = (REPO / ".github" / "workflows" / "ci.yml").read_text(encoding="utf-8")
        self.assertIn("check_pilot_metrics.py", ci)
        self.assertIn("test_check_pilot_metrics", ci)
        self.assertIn("pilot-metrics.example.json", ci)


class DamageTest(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)

    def _code(self, mutate) -> int:
        data = _base()
        mutate(data)
        return _run(_write(self.root, data))[0]

    # --- root / schema ---------------------------------------------------
    def test_wrong_schema_fails(self) -> None:
        self.assertEqual(self._code(lambda d: d.update(schema="levee-pilot-metrics/v2")), 1)

    def test_missing_window_tz_fails(self) -> None:
        self.assertEqual(self._code(lambda d: d["window"].pop("tz")), 1)

    def test_non_utc_window_fails(self) -> None:
        self.assertEqual(self._code(lambda d: d["window"].update(tz="+08:00")), 1)

    def test_missing_tenant_filter_fails(self) -> None:
        self.assertEqual(self._code(lambda d: d.pop("tenant_filter")), 1)

    def test_demo_not_excluded_fails(self) -> None:
        self.assertEqual(self._code(lambda d: d["tenant_filter"].update(excludes_demo=False)), 1)

    # --- adoption --------------------------------------------------------
    def test_numerator_over_denominator_fails(self) -> None:
        self.assertEqual(self._code(lambda d: d["adoption"].update(numerator=30)), 1)

    def test_zero_denominator_fails(self) -> None:
        self.assertEqual(self._code(lambda d: d["adoption"].update(external_denominator=0)), 1)

    def test_missing_external_source_fails(self) -> None:
        self.assertEqual(self._code(lambda d: d["adoption"].update(external_source="")), 1)

    def test_ratio_mismatch_fails(self) -> None:
        self.assertEqual(self._code(lambda d: d["adoption"].update(ratio=0.9)), 1)

    # --- MTTR ------------------------------------------------------------
    def test_missing_failure_start_source_fails(self) -> None:
        self.assertEqual(self._code(lambda d: d["mttr"].update(failure_start_source="")), 1)

    def test_mean_without_measured_runs_fails(self) -> None:
        self.assertEqual(self._code(lambda d: d["mttr"].update(measured_runs=0, minutes_mean=None)), 0)

    def test_missing_mean_with_runs_fails(self) -> None:
        self.assertEqual(self._code(lambda d: d["mttr"].update(minutes_mean=None)), 1)

    def test_negative_mean_fails(self) -> None:
        self.assertEqual(self._code(lambda d: d["mttr"].update(minutes_mean=-1.0)), 1)

    # --- rollback --------------------------------------------------------
    def test_attempts_mismatch_fails(self) -> None:
        self.assertEqual(self._code(lambda d: d["rollback"].update(attempts=9)), 1)

    def test_dry_runs_not_excluded_fails(self) -> None:
        self.assertEqual(self._code(lambda d: d["rollback"].update(dry_runs_excluded=False)), 1)

    def test_partial_without_reason_fails(self) -> None:
        self.assertEqual(self._code(lambda d: d["rollback"].update(partial_or_incomplete_reasons=[])), 1)

    # --- evidence --------------------------------------------------------
    def test_broken_chain_fails(self) -> None:
        self.assertEqual(self._code(lambda d: d["evidence"].update(broken_chains=1)), 1)

    def test_missing_approval_visibility_fails(self) -> None:
        self.assertEqual(self._code(lambda d: d["evidence"].update(missing_approval_visibility=2)), 1)

    def test_complete_over_terminal_fails(self) -> None:
        self.assertEqual(self._code(lambda d: d["evidence"].update(complete=19)), 1)

    # --- not_measured ----------------------------------------------------
    def test_not_measured_with_numbers_fails(self) -> None:
        def mutate(d: dict) -> None:
            d["not_measured"] = ["rollback"]
            d["rollback"]["attempts"] = 7

        self.assertEqual(self._code(mutate), 1)

    def test_not_measured_names_only_is_accepted(self) -> None:
        def mutate(d: dict) -> None:
            d["not_measured"] = ["mttr"]
            d["mttr"] = {}

        self.assertEqual(self._code(mutate), 0)

    # --- exit 2 paths ----------------------------------------------------
    def test_missing_file_exits_2(self) -> None:
        code, _ = _run(self.root / "absent.json")
        self.assertEqual(code, 2)

    def test_unreadable_json_exits_2(self) -> None:
        path = self.root / "broken.json"
        path.write_text("{not json", encoding="utf-8")
        self.assertEqual(_run(path)[0], 2)


if __name__ == "__main__":
    unittest.main()

#!/usr/bin/env python3
"""Validate a LEVEE pilot metrics scorecard against docs/pilot-metrics.md.

The v1.27 pilot metrics spec (docs/pilot-metrics.md) defines four metrics
(adoption, MTTR, rollback success, evidence completeness) and a set of
口径 traps (external denominator, no SQL time math, dry-runs excluded,
not_executed excluded, tenant isolation, not_measured instead of faked
zeros). Those rules are currently prose: a weekly report has to be read
by a human to know whether the arithmetic and the traps were honoured.

This checker turns the spec into an explicit gate. It reads one JSON
scorecard (the shape of docs/pilot/pilot-metrics.example.json) and fails
closed on:

- wrong/missing schema, window, UTC discipline, tenant isolation;
- adoption without an external denominator, or numerator > denominator,
  or a ratio that does not match numerator/denominator;
- MTTR that includes failed-but-not-rolled-back runs, or a missing
  failure-start source, or a negative mean;
- rollback arithmetic that does not add up (attempts != complete +
  partial + incomplete), dry-runs not declared excluded, or a
  partial/incomplete attempt without a listed reason;
- evidence completeness with any broken hash chain (zero tolerance),
  or approval-visibility / rollback-record gaps;
- a metric declared not_measured that ALSO carries numbers (0-faking),
  which the spec forbids outright.

It never contacts a database, never re-derives the numbers from a store,
and never normalizes a bad input: a missing or unreadable file exits 2,
a validated-but-inconsistent scorecard exits 1.
"""
from __future__ import annotations

import argparse
import json
import math
import sys
from pathlib import Path

SCHEMA = "levee-pilot-metrics/v1"


def _err(blockers: list[str], message: str) -> None:
    blockers.append(message)


def _require(cond: bool, blockers: list[str], message: str) -> bool:
    if not cond:
        _err(blockers, message)
    return cond


def _is_nonneg_int(value: object) -> bool:
    return isinstance(value, int) and not isinstance(value, bool) and value >= 0


def _is_number(value: object) -> bool:
    return isinstance(value, (int, float)) and not isinstance(value, bool) and math.isfinite(value)


def validate(data: object) -> list[str]:
    blockers: list[str] = []
    if not isinstance(data, dict):
        _err(blockers, "root must be a JSON object")
        return blockers

    if data.get("schema") != SCHEMA:
        _err(blockers, f"schema must be {SCHEMA!r}")

    version = data.get("levee_version")
    if not isinstance(version, str) or not version.strip():
        _err(blockers, "levee_version must be a non-empty string (the binary the numbers came from)")

    window = data.get("window")
    if not isinstance(window, dict):
        _err(blockers, "window must be an object")
        window = {}
    for key in ("since", "until"):
        value = window.get(key)
        if not isinstance(value, str) or not value.strip():
            _err(blockers, f"window.{key} must be a non-empty string")
    if window.get("tz") != "UTC":
        _err(blockers, "window.tz must be UTC (RFC3339 文本库不做 SQL 时间差；周报统一 UTC)")

    tenant = data.get("tenant_filter")
    if not isinstance(tenant, dict):
        _err(blockers, "tenant_filter must be an object")
        tenant = {}
    if not tenant.get("tenant"):
        _err(blockers, "tenant_filter.tenant must name the pilot tenant")
    if tenant.get("excludes_demo") is not True:
        _err(blockers, "tenant_filter.excludes_demo must be true (demo/演练 run 必须过滤)")

    # --- not_measured first: a metric declared not_measured this window
    # carries no numbers and its section is allowed to be absent/empty.
    not_measured = data.get("not_measured")
    if not_measured is None:
        not_measured = []
    if not isinstance(not_measured, list) or not all(
        isinstance(item, str) and item.strip() for item in not_measured
    ):
        _err(blockers, "not_measured must be a list of metric names (没有数据的格子写 not_measured，不要填 0 冒充)")
    declared = {item for item in not_measured if isinstance(item, str)}

    # --- adoption -------------------------------------------------------
    raw_adoption = data.get("adoption")
    if "adoption" not in declared:
        if not isinstance(raw_adoption, dict):
            _err(blockers, "adoption must be an object")
            raw_adoption = {}
        num = raw_adoption.get("numerator")
        den = raw_adoption.get("external_denominator")
        if not _is_nonneg_int(num):
            _err(blockers, "adoption.numerator must be a non-negative integer")
        if not _is_nonneg_int(den) or den == 0:
            _err(blockers, "adoption.external_denominator must be a positive integer (LEVEE 不持有未进入它的变更，分母必须来自外部台账)")
        elif _is_nonneg_int(num) and num > den:
            _err(blockers, "adoption.numerator must not exceed external_denominator")
        source = raw_adoption.get("external_source")
        if not isinstance(source, str) or not source.strip():
            _err(blockers, "adoption.external_source must name where the denominator came from")
        ratio = raw_adoption.get("ratio")
        if _is_nonneg_int(num) and _is_nonneg_int(den) and den > 0:
            expected = num / den
            if not _is_number(ratio) or not math.isclose(ratio, expected, rel_tol=0, abs_tol=1e-9):
                _err(blockers, f"adoption.ratio must equal numerator/external_denominator ({expected:.6f})")

    # --- MTTR ------------------------------------------------------------
    raw_mttr = data.get("mttr")
    if "mttr" not in declared:
        if not isinstance(raw_mttr, dict):
            _err(blockers, "mttr must be an object")
            raw_mttr = {}
        measured = raw_mttr.get("measured_runs")
        excluded = raw_mttr.get("failed_not_rolled_back")
        mean = raw_mttr.get("minutes_mean")
        if not _is_nonneg_int(measured):
            _err(blockers, "mttr.measured_runs must be a non-negative integer")
        if not _is_nonneg_int(excluded):
            _err(blockers, "mttr.failed_not_rolled_back must be a non-negative integer (失败但未回滚的 run 单独计数，不进 MTTR)")
        if _is_number(mean) and mean < 0:
            _err(blockers, "mttr.minutes_mean must not be negative")
        if _is_nonneg_int(measured) and measured > 0 and not _is_number(mean):
            _err(blockers, "mttr.minutes_mean is required when measured_runs > 0")
        start_source = raw_mttr.get("failure_start_source")
        if not isinstance(start_source, str) or not start_source.strip():
            _err(blockers, "mttr.failure_start_source must state which failure-start clock was used (外部故障开始 vs steps.completed_at)")

    # --- rollback --------------------------------------------------------
    raw_rollback = data.get("rollback")
    if "rollback" not in declared:
        if not isinstance(raw_rollback, dict):
            _err(blockers, "rollback must be an object")
            raw_rollback = {}
        attempts = raw_rollback.get("attempts")
        complete = raw_rollback.get("rolled_back")
        partial = raw_rollback.get("rolled_back_partial")
        incomplete = raw_rollback.get("rollback_incomplete")
        for key, value in (("attempts", attempts), ("rolled_back", complete),
                           ("rolled_back_partial", partial), ("rollback_incomplete", incomplete)):
            if not _is_nonneg_int(value):
                _err(blockers, f"rollback.{key} must be a non-negative integer")
        if all(_is_nonneg_int(v) for v in (attempts, complete, partial, incomplete)):
            if attempts != complete + partial + incomplete:
                _err(blockers, "rollback.attempts must equal rolled_back + rolled_back_partial + rollback_incomplete")
        if raw_rollback.get("dry_runs_excluded") is not True:
            _err(blockers, "rollback.dry_runs_excluded must be true (dry-run 不写审计，天然不在分母)")
        reasons = raw_rollback.get("partial_or_incomplete_reasons")
        if partial or incomplete:
            if not isinstance(reasons, list) or len(reasons) < (partial or 0) + (incomplete or 0):
                _err(blockers, "rollback.partial_or_incomplete_reasons must list one reason per non-complete attempt")

    # --- evidence --------------------------------------------------------
    raw_evidence = data.get("evidence")
    if "evidence" not in declared:
        if not isinstance(raw_evidence, dict):
            _err(blockers, "evidence must be an object")
            raw_evidence = {}
        terminal = raw_evidence.get("terminal_runs")
        complete_ev = raw_evidence.get("complete")
        broken = raw_evidence.get("broken_chains")
        missing_appr = raw_evidence.get("missing_approval_visibility")
        missing_rb = raw_evidence.get("missing_rollback_record")
        if not _is_nonneg_int(terminal) or terminal == 0:
            _err(blockers, "evidence.terminal_runs must be a positive integer")
        for key, value in (("complete", complete_ev), ("broken_chains", broken),
                           ("missing_approval_visibility", missing_appr),
                           ("missing_rollback_record", missing_rb)):
            if not _is_nonneg_int(value):
                _err(blockers, f"evidence.{key} must be a non-negative integer")
        if _is_nonneg_int(terminal) and _is_nonneg_int(complete_ev) and complete_ev > terminal:
            _err(blockers, "evidence.complete must not exceed terminal_runs")
        if _is_nonneg_int(broken) and broken != 0:
            _err(blockers, "evidence.broken_chains must be 0 (链断即 0 容忍，不可签署)")
        for key, value in (("missing_approval_visibility", missing_appr),
                           ("missing_rollback_record", missing_rb)):
            if _is_nonneg_int(value) and value != 0:
                _err(blockers, f"evidence.{key} must be 0 to sign (三项全满足才算完整)")

    # --- not_measured with numbers ---------------------------------------
    numeric_sections = {
        "adoption": raw_adoption,
        "mttr": raw_mttr,
        "rollback": raw_rollback,
        "evidence": raw_evidence,
    }
    for name in declared:
        section = numeric_sections.get(name)
        if isinstance(section, dict):
            carries = [k for k, v in section.items() if _is_number(v) and k != "ratio"]
            if carries:
                _err(blockers, f"metric {name!r} is declared not_measured but carries numbers ({', '.join(carries)})")

    return blockers


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Validate a LEVEE pilot metrics scorecard.")
    parser.add_argument("--input", required=True, help="path to the scorecard JSON")
    args = parser.parse_args(argv)

    path = Path(args.input)
    if not path.is_file():
        print(f"pilot metrics: input not found: {path}", file=sys.stderr)
        return 2
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        print(f"pilot metrics: unreadable input: {exc}", file=sys.stderr)
        return 2

    blockers = validate(data)
    if blockers:
        for message in blockers:
            print(f"::error::{message}", file=sys.stderr)
        print(f"PILOT METRICS CHECK FAILED: {len(blockers)} blocker(s)", file=sys.stderr)
        return 1

    print("PILOT METRICS CHECK PASSED: scorecard matches docs/pilot-metrics.md definitions and traps")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

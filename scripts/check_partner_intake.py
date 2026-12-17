#!/usr/bin/env python3
"""Validate a sanitized design-partner intake for the LEVEE DB pilot.

The v1.5 pilot package (docs/pilot/db-change-package-2026-12.md) only works if
the partner brings a real but non-production database change, named approval and
audit roles, and a declared rollback strategy. This checker turns those
conditions into an explicit onboarding gate instead of leaving them to memory.

It reads JSON only (the release-gate Python environment has no PyYAML) and never
contacts the partner environment. A raw connection string or a production
environment is rejected, not normalized.
"""
from __future__ import annotations

import argparse
import json
from pathlib import Path
import re
import sys

SCHEMA = "levee-design-partner-intake/v1"
SECRET_REFERENCE = re.compile(r"^(vault|secret|env)://[A-Za-z0-9_./:-]+$|^env:[A-Z_][A-Z0-9_]*$")
RAW_SECRET_PATTERNS = (
    re.compile(r"@tcp\(", re.IGNORECASE),
    re.compile(r"(?:postgres|postgresql|mysql)://", re.IGNORECASE),
    re.compile(r"\b(?:password|passwd|pwd)\s*=", re.IGNORECASE),
    re.compile(r"-----BEGIN [A-Z ]*PRIVATE KEY-----"),
)
ALLOWED_ENVIRONMENTS = {"non_production", "staging", "lab"}
ALLOWED_DATABASES = {"mysql", "postgresql"}
ALLOWED_ROLLBACK = {"snapshot", "undo", "compensating"}


def find_raw_secret(value: object, path: str = "") -> str:
    """Return the JSON path of the first raw secret-looking string, if any."""
    if isinstance(value, dict):
        for key, item in value.items():
            found = find_raw_secret(item, f"{path}.{key}" if path else str(key))
            if found:
                return found
    elif isinstance(value, list):
        for index, item in enumerate(value):
            found = find_raw_secret(item, f"{path}[{index}]")
            if found:
                return found
    elif isinstance(value, str):
        for pattern in RAW_SECRET_PATTERNS:
            if pattern.search(value):
                return path or "<root>"
    return ""



def text(value: object) -> str:
    return value.strip() if isinstance(value, str) else ""


def require_text(data: dict, key: str, label: str, blockers: list[str], *, minimum: int = 1) -> str:
    value = text(data.get(key))
    if len(value) < minimum:
        blockers.append(f"{label} is required (minimum {minimum} characters)")
    return value


def require_true(data: dict, key: str, label: str, blockers: list[str]) -> None:
    if data.get(key) is not True:
        blockers.append(f"{label} must be explicitly true")


def require_int(data: dict, key: str, label: str, blockers: list[str]) -> int | None:
    value = data.get(key)
    if not isinstance(value, int) or isinstance(value, bool) or value <= 0:
        blockers.append(f"{label} must be a positive integer")
        return None
    return value


def validate(payload: object) -> dict:
    blockers: list[str] = []
    warnings: list[str] = []
    if not isinstance(payload, dict):
        return {
            "schema_version": SCHEMA,
            "ready": False,
            "blockers": ["intake must be a JSON object"],
            "warnings": [],
            "fit_score": 0,
            "next_actions": ["replace the intake with a JSON object matching the example"],
        }

    if payload.get("schema_version") != SCHEMA:
        blockers.append(f"schema_version must be {SCHEMA}")

    secret_path = find_raw_secret(payload)
    if secret_path:
        blockers.append(
            f"intake contains raw connection material at {secret_path}; "
            "use a vault://, secret:// or env: reference"
        )

    partner = payload.get("partner")
    if not isinstance(partner, dict):
        partner = {}
        blockers.append("partner object is required")
    require_text(partner, "name", "partner.name", blockers)
    require_text(partner, "contact", "partner.contact", blockers)
    headcount = require_int(partner, "headcount", "partner.headcount", blockers)

    icp = payload.get("icp")
    if not isinstance(icp, dict):
        icp = {}
        blockers.append("icp object is required")
    database = text(icp.get("core_database")).lower()
    if database not in ALLOWED_DATABASES:
        blockers.append("icp.core_database must be mysql or postgresql")
    require_text(icp, "database_version", "icp.database_version", blockers)
    volume = require_int(icp, "production_change_volume_per_year", "icp.production_change_volume_per_year", blockers)

    scenario = payload.get("scenario")
    if not isinstance(scenario, dict):
        scenario = {}
        blockers.append("scenario object is required")
    environment = text(scenario.get("environment")).lower()
    if environment not in ALLOWED_ENVIRONMENTS:
        blockers.append("scenario.environment must be non_production, staging or lab (production is not a pilot target)")
    if scenario.get("contains_production_data") is not False:
        blockers.append("scenario.contains_production_data must be explicitly false")
    require_text(scenario, "description", "scenario.description", blockers, minimum=30)
    rollback = text(scenario.get("rollback_strategy")).lower()
    if rollback not in ALLOWED_ROLLBACK:
        blockers.append("scenario.rollback_strategy must be snapshot, undo or compensating")
    require_text(scenario, "rollback_strategy_detail", "scenario.rollback_strategy_detail", blockers, minimum=20)

    roles = payload.get("roles")
    if not isinstance(roles, dict):
        roles = {}
        blockers.append("roles object is required")
    dba = require_text(roles, "dba", "roles.dba", blockers).lower()
    approver = require_text(roles, "approver", "roles.approver", blockers).lower()
    auditor = require_text(roles, "auditor", "roles.auditor", blockers).lower()
    require_text(roles, "evidence_owner", "roles.evidence_owner", blockers)
    if dba and approver and dba == approver:
        blockers.append("roles.dba and roles.approver must be different people (the DBA cannot be the sole approver)")
    if dba and auditor and dba == auditor:
        blockers.append("roles.dba and roles.auditor must be different people")
    if approver and auditor and approver == auditor:
        blockers.append("roles.approver and roles.auditor must be different people")

    security = payload.get("security")
    if not isinstance(security, dict):
        security = {}
        blockers.append("security object is required")
    secret_ref = text(security.get("dsn_secret_reference"))
    if not secret_ref:
        blockers.append("security.dsn_secret_reference is required")
    elif not SECRET_REFERENCE.match(secret_ref):
        blockers.append("security.dsn_secret_reference must be a vault://, secret:// or env: reference, never a raw DSN")
    require_true(security, "sanitized_evidence", "security.sanitized_evidence", blockers)
    require_true(security, "data_handling_agreed", "security.data_handling_agreed", blockers)

    commitments = payload.get("commitments")
    if not isinstance(commitments, dict):
        commitments = {}
        blockers.append("commitments object is required")
    require_true(commitments, "real_nonprod_change", "commitments.real_nonprod_change", blockers)
    require_true(commitments, "two_feedback_sessions", "commitments.two_feedback_sessions", blockers)
    require_true(commitments, "accepts_no_sla", "commitments.accepts_no_sla", blockers)

    evidence = payload.get("evidence")
    if not isinstance(evidence, dict):
        evidence = {}
        blockers.append("evidence object is required")
    require_text(evidence, "contact", "evidence.contact", blockers)
    retention = require_int(evidence, "retention_days", "evidence.retention_days", blockers)
    if retention is not None and retention < 7:
        blockers.append("evidence.retention_days must be at least 7")

    if headcount is not None and not 50 <= headcount <= 500:
        warnings.append("partner.headcount is outside the primary ICP (50-500); record the deviation")
    if volume is not None and not 100 <= volume <= 1000:
        warnings.append("production change volume is outside the primary ICP (100-1000/year); record the deviation")

    score = max(0, 100 - 15 * len(blockers) - 5 * len(warnings))
    next_actions = [f"resolve: {item}" for item in blockers]
    if not blockers:
        next_actions = [
            "schedule the 30-minute pilot review with the named approver and auditor",
            "collect the sanitized evidence bundle after the first non-production change",
        ]
    return {
        "schema_version": SCHEMA,
        "ready": not blockers,
        "blockers": blockers,
        "warnings": warnings,
        "fit_score": score,
        "next_actions": next_actions,
    }


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--input", required=True, type=Path, help="sanitized partner intake JSON")
    parser.add_argument("--json", action="store_true", help="emit a machine-readable verdict")
    args = parser.parse_args()
    try:
        payload = json.loads(args.input.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        print(f"partner intake unreadable: {exc}", file=sys.stderr)
        return 2
    verdict = validate(payload)
    if args.json:
        print(json.dumps(verdict, indent=2, ensure_ascii=False))
    else:
        state = "READY" if verdict["ready"] else "BLOCKED"
        print(f"partner intake: {state} (fit_score={verdict['fit_score']})")
        for item in verdict["blockers"]:
            print(f"  blocker: {item}")
        for item in verdict["warnings"]:
            print(f"  warning: {item}")
        for item in verdict["next_actions"]:
            print(f"  next: {item}")
    return 0 if verdict["ready"] else 1


if __name__ == "__main__":
    raise SystemExit(main())

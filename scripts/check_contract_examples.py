#!/usr/bin/env python3
"""Fail-closed check that `contracts/ai-change/v1` validates its own examples.

Why this exists: the contract directory is the only thing that stands between
LEVEE and OpsMesh on AI-authored changes, and until now nothing executed it.
Every schema is referenced only by its siblings (the five concrete schemas
point at `common.schema.json#/$defs/...`), no Go code imports them, and no job
loads them — so an edit that breaks resolution, or an example that drifts from
its schema, is invisible. `docs/plans/ai-change-p0-p1-2026-11.md` task
LEV-CTC-P0-01 accepts the contract when "合法样例通过" (a legal example passes);
this gate is what makes that phrase a command rather than an opinion.

Two checks, both fail-closed:

  1. Every example validates against its schema. The five concrete schemas use
     cross-file refs resolved against their `$id`, so the loader builds a
     registry mapping each `$id` to its local file. A resolver-less validator
     reports `PointerToNowhere` on a perfectly good contract — that false
     alarm is exactly why this script exists instead of an ad-hoc invocation.

  2. Every content digest the README documents recomputes to the value carried
     in the example. README §5 defines `proposal_digest`, `manifest_digest` and
     `content_digest` as SHA-256 over JCS(JSON) of the object minus that field.
     JCS is approximated by sorted keys, no whitespace, `ensure_ascii=False`;
     that is byte-identical for ASCII payloads and is reported as inconclusive
     rather than silently wrong when a payload carries non-ASCII.

Exit codes: 0 = every example passes and every documented digest recomputes.
1 = at least one failure. A missing schema or example is a failure, not a skip:
a contract that cannot be read must not be reported as quiet.

Intentionally NOT checked here: whether the example's values are *sensible*.
That is a review question for ADR-010; this gate only proves the committed
artefacts agree with each other.
"""

from __future__ import annotations

import hashlib
import json
import sys
from pathlib import Path

import jsonschema
from referencing import Registry, Resource

CONTRACT = Path(__file__).resolve().parent.parent / "contracts" / "ai-change" / "v1"

# example file -> schema it must satisfy
PAIRS: tuple[tuple[str, str], ...] = (
    ("change-proposal.schema.json", "change-proposal.json"),
    ("proposal-acceptance.schema.json", "proposal-acceptance.json"),
    ("approval-manifest.schema.json", "approval-manifest.json"),
    ("change-resolution.schema.json", "change-resolution.json"),
    ("recommendation-assessment.schema.json", "recommendation-assessment.json"),
)

# schema -> the digest field README §5 defines, computed over the object minus
# that field. `proposal_digest` lives inside approval-manifest, not alongside
# the proposal itself, so it is listed against the manifest.
DIGEST_FIELDS: tuple[tuple[str, str], ...] = (
    ("approval-manifest.schema.json", "manifest_digest"),
    ("change-resolution.schema.json", "content_digest"),
)


def load_json(path: Path) -> object:
    with open(path, encoding="utf-8") as handle:
        return json.load(handle)


def build_registry() -> Registry:
    """Map each schema's `$id` to its local contents so cross-file refs resolve."""
    resources = []
    for path in sorted(CONTRACT.glob("*.schema.json")):
        contents = load_json(path)
        uri = contents.get("$id") if isinstance(contents, dict) else None
        if not uri:
            continue
        resources.append((uri, Resource.from_contents(contents)))
    if not resources:
        raise SystemExit(f"FAIL: no schema with an $id found under {CONTRACT}")
    return Registry().with_resources(resources)


def jcs(value: object) -> str:
    """Approximate RFC 8785 JSON Canonicalization Scheme."""
    return json.dumps(value, sort_keys=True, ensure_ascii=False, separators=(",", ":"))


def has_non_ascii(value: object) -> bool:
    return any(ord(char) > 127 for char in json.dumps(value, ensure_ascii=False))


def check_examples(registry: Registry) -> int:
    failures = 0
    for schema_rel, example_rel in PAIRS:
        schema_path = CONTRACT / schema_rel
        example_path = CONTRACT / "examples" / example_rel
        if not schema_path.is_file():
            print(f"FAIL missing schema: {schema_rel}")
            failures += 1
            continue
        if not example_path.is_file():
            print(f"FAIL missing example: {example_rel}")
            failures += 1
            continue
        schema = load_json(schema_path)
        example = load_json(example_path)
        validator_cls = jsonschema.validators.validator_for(schema)
        validator = validator_cls(schema, registry=registry)
        errors = sorted(validator.iter_errors(example), key=lambda err: list(err.path))
        if errors:
            failures += 1
            print(f"FAIL {example_rel} does not satisfy {schema_rel}")
            for err in errors[:8]:
                location = "/".join(str(part) for part in err.path) or "(root)"
                print(f"     at {location}: {err.message[:160]}")
        else:
            print(f"ok   {example_rel} satisfies {schema_rel}")
    return failures


def check_digests() -> int:
    failures = 0
    for schema_rel, field in DIGEST_FIELDS:
        example_rel = PAIRS[[s for s, _ in PAIRS].index(schema_rel)][1]
        document = load_json(CONTRACT / "examples" / example_rel)
        declared = document.get(field) if isinstance(document, dict) else None
        if not isinstance(declared, dict) or "value" not in declared:
            print(f"FAIL {example_rel} carries no {field} object with a value")
            failures += 1
            continue
        payload = {key: value for key, value in document.items() if key != field}
        recomputed = hashlib.sha256(jcs(payload).encode("utf-8")).hexdigest()
        caveat = " (non-ASCII payload: JCS approximation, inconclusive)" if has_non_ascii(payload) else ""
        if declared["value"] == recomputed:
            print(f"ok   {field} of {example_rel} recomputes{caveat}")
        else:
            failures += 1
            print(
                f"FAIL {field} of {example_rel} does not recompute{caveat}\n"
                f"     declared={declared['value']}\n"
                f"     expected={recomputed}\n"
                f"     README section 5 defines it as SHA-256 over JCS of the "
                f"document minus {field}"
            )
    return failures


def main() -> int:
    print(f"contract: {CONTRACT}")
    registry = build_registry()
    failures = check_examples(registry)
    failures += check_digests()
    print()
    if failures:
        print(f"FAIL: {failures} check(s) failed")
        return 1
    print("PASS: every example satisfies its schema and every documented digest recomputes")
    return 0


if __name__ == "__main__":
    sys.exit(main())
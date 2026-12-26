#!/usr/bin/env python3
"""check_ga_gate.py — the GA entry gate for LEVEE.

The repo-side preconditions for cutting a GA release are machine
checkable; the external evidence (a real clean install, a multi-week
soak, ops assets, signed design-partner pilots) is not. This checker
keeps that boundary explicit instead of letting a green CI stand in
for a GA decision:

- Repo-side preconditions are HARD failures (exit 1):
  1. a newest tag exists on the remote;
  2. its release notes exist;
  3. the CHANGELOG section for it is cut (not marked 未切版);
  4. Helm appVersion / values.image.tag point at it;
  5. README 当前版本 points at it;
  6. the GitHub Release for it exists, is NOT a draft and NOT a
     prerelease (a GA candidate must be a real release);
  7. the release carries the expected asset set: the six platform
     packages, checksums.txt plus its keyless Sigstore bundle
     (checksums.txt.sigstore.json), the Helm chart (levee-chart_<version>.tgz),
     and one SPDX JSON SBOM per platform archive (*.sbom.json).
- External evidence is declared in a JSON file (--evidence) that a
  human signs: every required item (A-4 real-environment install,
  A-5 multi-node soak, D-2 ops assets, design-partner pilots with
  recorded metrics) must be `closed` with an evidence pointer that
  exists (a URL or a repository-relative path) and an ISO date. The
  JSON alone is not enough: a detached Ed25519 signature over the
  exact file bytes (default <evidence>.sig) must verify against the
  committed public key (default docs/ga-evidence-pubkey.ed25519). The
  private key belongs to the GA decision owner and is never stored in
  the repo — an agent that shares the GitHub token cannot forge a
  closing declaration by itself. A missing/declared-open item, a
  missing key or a bad signature fails closed — the machine refuses
  to decide external facts, and it refuses to guess when the
  declaration is absent.

Exit codes: 0 = repo-side green AND all external items closed;
1 = blockers; 2 = unreadable inputs.

Usage:
    python scripts/check_ga_gate.py [--evidence PATH] [--evidence-sig PATH] [--pubkey PATH]
"""
from __future__ import annotations

import argparse
import base64
import datetime
import json
import re
import subprocess
import sys
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
REQUIRED_EXTERNAL = ("A-4", "A-5", "D-2", "PILOT")
PLATFORM_ARCHIVES = (
    "linux_amd64.tar.gz",
    "linux_arm64.tar.gz",
    "darwin_amd64.tar.gz",
    "darwin_arm64.tar.gz",
    "windows_amd64.zip",
    "windows_arm64.zip",
)
RELEASE = "https://github.com/Levango7/Levee/releases/tag"
# Trust anchor for the external-evidence declaration: the raw 32-byte Ed25519
# public key (base64 one-liner) of the GA decision owner. The matching private
# key never enters the repository (see scripts/ga_evidence_signing.py).
GA_EVIDENCE_PUBKEY = REPO / "docs" / "ga-evidence-pubkey.ed25519"
EVIDENCE_SIG_SUFFIX = ".sig"
# Shape check for an evidence pointer: a URL (https/http) or a repo-relative
# path. Anything else fails closed instead of being waved through as "some
# string".
_URL_RE = re.compile(r"^https?://\S+$")


def _run(args: list[str]) -> str:
    proc = subprocess.run(
        args, capture_output=True, text=True, check=False, cwd=REPO
    )
    return proc.stdout.strip()


def _remote_tags() -> list[str]:
    """Remote tag names, without the `^{}` peeled-ref suffix."""
    out = _run(["git", "ls-remote", "--tags", "origin"])
    names = []
    for line in out.splitlines():
        ref = line.split("\t")[1].rsplit("/", 1)[-1]
        if ref.endswith("^{}"):
            ref = ref[:-3]
        names.append(ref)
    return names


def newest_tag(tags: list[str]) -> str:
    """Newest semver tag; a GA tag wins over an rc of the same version."""
    def sort_key(name: str) -> tuple:
        numbers = [int(part) for part in re.findall(r"\d+", name)[:3]]
        match = re.search(r"[-.]rc\.?(\d+)", name)
        # A GA tag (no rc suffix) sorts AFTER an rc of the same version.
        prerelease = 0 if match else 1
        rc = int(match.group(1)) if match else 0
        return (*numbers, prerelease, rc)

    versions = sorted(
        (t for t in tags if t.startswith("v") and re.match(r"^v\d+\.\d+\.\d+", t)),
        key=sort_key,
    )
    return versions[-1] if versions else ""


def read_changelog() -> str:
    return (REPO / "CHANGELOG.md").read_text(encoding="utf-8")


def changelog_section_cut(changelog: str, tag: str) -> bool:
    """True when the tag's section exists and is not marked 未切版."""
    pattern = re.compile(rf"^## \[{re.escape(tag)}\][^\n]*\n(.*?)(?=^## \[|\Z)", re.M | re.S)
    match = pattern.search(changelog)
    if not match:
        return False
    body = match.group(1)
    for line in body.splitlines():
        if line.strip().startswith(">") and "未切版" in line:
            return False
    return True


def read_helm_versions() -> tuple[str, str]:
    chart = (REPO / "deploy" / "helm" / "levee" / "Chart.yaml").read_text(encoding="utf-8")
    values = (REPO / "deploy" / "helm" / "levee" / "values.yaml").read_text(encoding="utf-8")
    app = re.search(r'^appVersion:\s*"([^"]+)"', chart, re.M)
    tag = re.search(r'^\s*tag:\s*"([^"]+)"', values, re.M)
    return (app.group(1) if app else "", tag.group(1) if tag else "")


def read_readme_version() -> str:
    text = (REPO / "README.md").read_text(encoding="utf-8")
    match = re.search(r"当前版本\s+(v[^\s。；;]+)", text)
    return match.group(1) if match else ""


def github_release(tag: str) -> dict:
    """Release facts, retried once (transient API 404s happen in CI)."""
    for _ in range(2):
        out = _run(
            [
                "gh",
                "api",
                f"repos/Levango7/Levee/releases/tags/{tag}",
                "--jq",
                "{draft: .draft, prerelease: .prerelease, assets: (.assets|length), "
                "assetNames: [.assets[].name]}",
            ]
        )
        if out:
            try:
                return json.loads(out)
            except json.JSONDecodeError:
                pass
        _run(["sleep", "2"])
    return {}


def required_release_assets(tag: str) -> list[str]:
    """Asset names the release pipeline attaches beyond the six platforms."""
    version = tag.lstrip("v")
    return [
        *(f"levee_{version}_{platform}" for platform in PLATFORM_ARCHIVES),
        "checksums.txt",
        "checksums.txt.sigstore.json",
        f"levee-chart_{version}.tgz",
    ]


def release_asset_problems(tag: str, asset_names: list[str]) -> list[str]:
    """Name-based asset check: exact count rots as supply-chain artifacts
    (SBOMs, signatures, chart) are added, so require the named set instead."""
    names = set(asset_names)
    problems = [
        f"GitHub Release for {tag} missing asset {name}"
        for name in required_release_assets(tag)
        if name not in names
    ]
    sboms = [name for name in names if name.endswith(".sbom.json")]
    if len(sboms) < len(PLATFORM_ARCHIVES):
        problems.append(
            f"GitHub Release for {tag} carries {len(sboms)} SBOM file(s), "
            f"expected at least {len(PLATFORM_ARCHIVES)} (*.sbom.json)"
        )
    return problems


def evidence_pointer_problem(item_id: str, pointer: str) -> str | None:
    """Validate one item's evidence pointer.

    The pointer is what a reviewer follows to check the claim, so the machine
    at least requires that it resolves to something: an http(s) URL, or a
    repository-relative path (optionally with a glob) that exists. A pointer
    into the future ("docs/soak-report.md" before the report exists) is the
    self-assertion this gate exists to stop.
    """
    text = pointer.strip()
    if not text:
        return f"external evidence {item_id} has no evidence pointer"
    token = text.split()[0]
    if _URL_RE.match(token):
        return None
    rel = token.split("§", 1)[0].rstrip(".,;:")
    if not rel or rel.startswith("/") or ".." in Path(rel).parts:
        return f"external evidence {item_id} pointer must be a repo-relative path or URL: {pointer!r}"
    if any(ch in rel for ch in "*?["):
        if not list(REPO.glob(rel)):
            return f"external evidence {item_id} pointer glob matches nothing: {rel!r}"
        return None
    if not (REPO / rel).exists():
        return f"external evidence {item_id} pointer does not exist in repo: {rel!r}"
    return None


def verify_evidence_signature(evidence_path: Path, sig_path: Path, pubkey_path: Path) -> list[str]:
    """Verify the detached Ed25519 signature over the exact evidence bytes.

    Fail-closed on every failure mode (missing key, missing signature, bad
    base64, signature/key mismatch). The committed public key is the trust
    anchor: an agent that shares the GitHub token can edit the JSON to claim
    every item is closed, but it cannot produce a signature the key accepts.
    """
    if not pubkey_path.is_file():
        return [
            f"GA evidence public key missing: {pubkey_path} "
            "(the GA decision owner generates a key offline and commits the public half; see docs/ga-gate.md)"
        ]
    if not sig_path.is_file():
        return [f"GA evidence signature missing: {sig_path} (sign with scripts/ga_evidence_signing.py sign)"]
    try:
        raw = base64.b64decode(pubkey_path.read_text(encoding="utf-8").strip(), validate=True)
    except (OSError, ValueError) as exc:
        return [f"GA evidence public key unreadable: {pubkey_path}: {exc}"]
    if len(raw) != 32:
        return [f"GA evidence public key must be 32 raw Ed25519 bytes (base64), got {len(raw)} bytes"]
    try:
        from cryptography.exceptions import InvalidSignature
        from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey
    except ImportError:
        return ["cannot verify GA evidence signature: Python package 'cryptography' is not installed"]
    key = Ed25519PublicKey.from_public_bytes(raw)
    try:
        sig = base64.b64decode(sig_path.read_text(encoding="utf-8").strip(), validate=True)
    except (OSError, ValueError) as exc:
        return [f"GA evidence signature unreadable: {sig_path}: {exc}"]
    try:
        key.verify(sig, evidence_path.read_bytes())
    except InvalidSignature:
        return [
            "GA evidence signature does not verify against the committed public key "
            "(the evidence JSON was modified, or it was signed with a different key)"
        ]
    return []


def validate_evidence(data: object) -> list[str]:
    """Validate the human-signed external-evidence declaration."""
    blockers: list[str] = []
    if not isinstance(data, dict):
        return ["evidence root must be a JSON object"]
    if data.get("schema") != "levee-ga-evidence/v1":
        blockers.append("evidence schema must be levee-ga-evidence/v1")
    owner = data.get("ga_decision_owner")
    if not isinstance(owner, str) or not owner.strip():
        blockers.append("ga_decision_owner must name the human who owns the GA call")
    items = data.get("items")
    if not isinstance(items, list):
        return blockers + ["evidence.items must be a list"]
    by_id = {}
    for item in items:
        if not isinstance(item, dict):
            blockers.append("every evidence item must be an object")
            continue
        item_id = item.get("id")
        if not isinstance(item_id, str) or not item_id.strip():
            blockers.append("every evidence item needs an id")
            continue
        by_id[item_id] = item
    for required in REQUIRED_EXTERNAL:
        item = by_id.get(required)
        if item is None:
            blockers.append(f"external evidence {required} is not declared (fail-closed)")
            continue
        if item.get("status") != "closed":
            blockers.append(f"external evidence {required} is not closed (status={item.get('status')!r})")
        pointer = item.get("evidence")
        if not isinstance(pointer, str) or not pointer.strip():
            blockers.append(f"external evidence {required} has no evidence pointer")
        else:
            problem = evidence_pointer_problem(required, pointer)
            if problem:
                blockers.append(problem)
        closed_at = item.get("closed_at")
        if not isinstance(closed_at, str) or not closed_at.strip():
            blockers.append(f"external evidence {required} has no closed_at date")
        else:
            try:
                datetime.date.fromisoformat(closed_at.strip())
            except ValueError:
                blockers.append(
                    f"external evidence {required} closed_at is not an ISO date (YYYY-MM-DD): {closed_at!r}"
                )
    return blockers


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="LEVEE GA entry gate.")
    parser.add_argument("--evidence", help="path to the signed external-evidence JSON")
    parser.add_argument(
        "--evidence-sig",
        help="detached Ed25519 signature over the evidence file bytes (default: <evidence>.sig)",
    )
    parser.add_argument(
        "--pubkey",
        default=str(GA_EVIDENCE_PUBKEY),
        help="committed Ed25519 public key, base64 of the raw 32 bytes (default: docs/ga-evidence-pubkey.ed25519)",
    )
    args = parser.parse_args(argv)

    blockers: list[str] = []

    tags = _remote_tags()
    if not tags:
        print("::error::no remote v* tags found", file=sys.stderr)
        return 2
    tag = newest_tag(tags)
    if not tag:
        print("::error::no semver v* tag found", file=sys.stderr)
        return 2

    version = tag.lstrip("v")
    if not (REPO / "docs" / "release-notes" / f"{tag}.md").is_file():
        blockers.append(f"release notes docs/release-notes/{tag}.md missing")

    changelog = read_changelog()
    if not changelog_section_cut(changelog, tag):
        blockers.append(f"CHANGELOG section for {tag} missing or still marked 未切版")

    app, image_tag = read_helm_versions()
    if app != version:
        blockers.append(f"Chart.yaml appVersion {app!r} != {version!r}")
    if image_tag != tag:
        blockers.append(f"values.yaml image.tag {image_tag!r} != {tag!r}")

    readme = read_readme_version()
    if readme != tag:
        blockers.append(f"README 当前版本 {readme!r} != {tag!r}")

    release = github_release(tag)
    if not release:
        blockers.append(f"GitHub Release for {tag} not found")
    else:
        if release.get("draft"):
            blockers.append(f"GitHub Release for {tag} is still a draft")
        if release.get("prerelease"):
            blockers.append(
                f"GitHub Release for {tag} is a prerelease — GA must flip prerelease=false"
            )
        blockers.extend(release_asset_problems(tag, release.get("assetNames") or []))

    evidence_path = Path(args.evidence) if args.evidence else None
    evidence_owner = ""
    if evidence_path is None:
        blockers.append(
            "external evidence declaration missing (pass --evidence; a GA call is a human decision, "
            "the machine refuses to decide external facts)"
        )
    elif not evidence_path.is_file():
        blockers.append(f"evidence file not found: {evidence_path}")
    else:
        try:
            evidence = json.loads(evidence_path.read_text(encoding="utf-8"))
        except (OSError, json.JSONDecodeError) as exc:
            blockers.append(f"evidence file unreadable: {exc}")
        else:
            blockers.extend(validate_evidence(evidence))
            evidence_owner = evidence.get("ga_decision_owner", "")
            sig_path = (
                Path(args.evidence_sig)
                if args.evidence_sig
                else evidence_path.with_name(evidence_path.name + EVIDENCE_SIG_SUFFIX)
            )
            blockers.extend(verify_evidence_signature(evidence_path, sig_path, Path(args.pubkey)))

    if blockers:
        for message in blockers:
            print(f"::error::{message}", file=sys.stderr)
        print(f"GA GATE FAILED: {len(blockers)} blocker(s) — {tag} is not GA-ready", file=sys.stderr)
        return 1

    print(
        f"GA GATE PASSED: repo-side preconditions green for {tag}; "
        f"external evidence {', '.join(REQUIRED_EXTERNAL)} closed and signed by {evidence_owner}"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

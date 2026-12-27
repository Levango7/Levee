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
import os
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

REPO = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(REPO / "scripts"))

import check_ga_gate  # noqa: E402
import ga_evidence_signing  # noqa: E402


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
        # Every pointer names an artifact that actually exists in the repo —
        # the gate now rejects pointers into the future.
        return {
            "schema": "levee-ga-evidence/v1",
            "ga_decision_owner": "Levango7",
            "items": [
                {"id": "A-4", "status": "closed", "evidence": "docs/platform-support-matrix.md §1", "closed_at": "2026-12-26"},
                {"id": "A-5", "status": "closed", "evidence": "docs/a4-install-drill-checklist.md", "closed_at": "2026-12-26"},
                {"id": "D-2", "status": "closed", "evidence": "deploy/lab/DEMOS.md", "closed_at": "2026-12-26"},
                {"id": "PILOT", "status": "closed", "evidence": "docs/pilot/", "closed_at": "2026-12-26"},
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

    def test_pointer_to_missing_artifact_fails(self) -> None:
        # A pointer into the future is the self-assertion this gate exists to
        # stop: the path must resolve to a real repository artifact.
        data = self._valid()
        data["items"][1]["evidence"] = "docs/soak-report.md"
        blockers = check_ga_gate.validate_evidence(data)
        self.assertTrue(any("does not exist in repo" in message for message in blockers), blockers)

    def test_url_pointer_is_accepted(self) -> None:
        data = self._valid()
        data["items"][1]["evidence"] = "https://example.invalid/soak-report"
        self.assertEqual(check_ga_gate.validate_evidence(data), [])

    def test_glob_pointer_is_accepted_when_it_matches(self) -> None:
        data = self._valid()
        data["items"][3]["evidence"] = "docs/pilot/*.md"
        self.assertEqual(check_ga_gate.validate_evidence(data), [])
        data["items"][3]["evidence"] = "docs/pilot/*.nonexistent"
        blockers = check_ga_gate.validate_evidence(data)
        self.assertTrue(any("glob matches nothing" in message for message in blockers), blockers)

    def test_pointer_escaping_the_repo_is_rejected(self) -> None:
        data = self._valid()
        data["items"][0]["evidence"] = "../outside/secret.txt"
        blockers = check_ga_gate.validate_evidence(data)
        self.assertTrue(any("repo-relative path or URL" in message for message in blockers), blockers)

    def test_closed_at_must_be_an_iso_date(self) -> None:
        data = self._valid()
        data["items"][0]["closed_at"] = "26/12/2026"
        blockers = check_ga_gate.validate_evidence(data)
        self.assertTrue(any("ISO date" in message for message in blockers), blockers)


class EvidenceSignatureTest(unittest.TestCase):
    """The detached Ed25519 signature is the trust anchor: an agent sharing the
    GitHub token can edit the evidence JSON, but it cannot sign for the owner."""

    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.dir = Path(self.tmp.name)
        self._env = mock.patch.dict(os.environ, {"GA_EVIDENCE_KEY_PASSWORD": "test-passphrase"})
        self._env.start()
        self.addCleanup(self._env.stop)
        self.key, self.pub = ga_evidence_signing.generate_keypair(self.dir / "keys")
        self.evidence = self.dir / "ga-evidence.json"
        self.evidence.write_text('{"schema":"levee-ga-evidence/v1"}\n', encoding="utf-8")
        self.sig = ga_evidence_signing.sign_evidence(self.key, self.evidence)

    def test_valid_signature_passes_the_gate_helper(self) -> None:
        self.assertEqual(
            check_ga_gate.verify_evidence_signature(self.evidence, self.sig, self.pub), []
        )

    def test_tampered_evidence_fails(self) -> None:
        self.evidence.write_text(
            self.evidence.read_text(encoding="utf-8").replace("v1", "v2"), encoding="utf-8"
        )
        problems = check_ga_gate.verify_evidence_signature(self.evidence, self.sig, self.pub)
        self.assertTrue(any("does not verify" in message for message in problems), problems)

    def test_missing_signature_fails(self) -> None:
        problems = check_ga_gate.verify_evidence_signature(self.evidence, self.dir / "nope.sig", self.pub)
        self.assertTrue(any("signature missing" in message for message in problems), problems)

    def test_missing_public_key_fails(self) -> None:
        problems = check_ga_gate.verify_evidence_signature(self.evidence, self.sig, self.dir / "nope.pub")
        self.assertTrue(any("public key missing" in message for message in problems), problems)

    def test_signature_from_another_key_fails(self) -> None:
        other_key, _other_pub = ga_evidence_signing.generate_keypair(self.dir / "other-keys")
        other_sig = ga_evidence_signing.sign_evidence(other_key, self.evidence, self.dir / "other.sig")
        problems = check_ga_gate.verify_evidence_signature(self.evidence, other_sig, self.pub)
        self.assertTrue(any("does not verify" in message for message in problems), problems)

    def test_malformed_public_key_fails(self) -> None:
        bad = self.dir / "bad.pub"
        bad.write_text("not-base64!!!\n", encoding="utf-8")
        problems = check_ga_gate.verify_evidence_signature(self.evidence, self.sig, bad)
        self.assertTrue(any("public key unreadable" in message for message in problems), problems)

    def test_keygen_refuses_to_overwrite_existing_key(self) -> None:
        with self.assertRaises(FileExistsError):
            ga_evidence_signing.generate_keypair(self.dir / "keys")

    def test_private_key_is_encrypted_at_rest(self) -> None:
        pem = self.key.read_text(encoding="utf-8")
        self.assertIn("BEGIN ENCRYPTED PRIVATE KEY", pem)
        self.assertNotIn("BEGIN PRIVATE KEY", pem)

    def test_keygen_refuses_without_password_env(self) -> None:
        with mock.patch.dict(os.environ):
            os.environ.pop("GA_EVIDENCE_KEY_PASSWORD", None)
            with self.assertRaises(ValueError) as ctx:
                ga_evidence_signing.generate_keypair(self.dir / "nopass-keys")
            self.assertIn("GA_EVIDENCE_KEY_PASSWORD", str(ctx.exception))
            rc = ga_evidence_signing.main(["keygen", "--out", str(self.dir / "nopass-keys")])
            self.assertEqual(rc, 2)
            self.assertFalse((self.dir / "nopass-keys" / "ga-evidence-ed25519.key").exists())

    def test_sign_refuses_unencrypted_private_key(self) -> None:
        # A plaintext PKCS8 key — the shape the retired rc.6 keypair was stored
        # in (readable by any process on the agent's host).
        serialization, Ed25519PrivateKey, _pub, _inv = ga_evidence_signing._crypto()
        plain = self.dir / "plain.key"
        plain.write_bytes(
            Ed25519PrivateKey.generate().private_bytes(
                serialization.Encoding.PEM,
                serialization.PrivateFormat.PKCS8,
                serialization.NoEncryption(),
            )
        )
        with self.assertRaises(ValueError) as ctx:
            ga_evidence_signing.sign_evidence(plain, self.evidence)
        self.assertIn("unencrypted", str(ctx.exception))
        rc = ga_evidence_signing.main(["sign", "--key", str(plain), "--evidence", str(self.evidence)])
        self.assertEqual(rc, 2)

    def test_signing_tool_verify_subcommand_roundtrip(self) -> None:
        self.assertEqual(
            ga_evidence_signing.main(
                [
                    "verify",
                    "--pubkey",
                    str(self.pub),
                    "--evidence",
                    str(self.evidence),
                    "--sig",
                    str(self.sig),
                ]
            ),
            0,
        )
        self.evidence.write_text("{}", encoding="utf-8")
        self.assertEqual(
            ga_evidence_signing.main(
                ["verify", "--pubkey", str(self.pub), "--evidence", str(self.evidence), "--sig", str(self.sig)]
            ),
            1,
        )


class ReleaseAssetSetTest(unittest.TestCase):
    """The GA release must carry supply-chain evidence, checked by name."""

    TAG = "v1.27.0"

    def _complete(self) -> list[str]:
        version = self.TAG.lstrip("v")
        archives = [f"levee_{version}_{platform}" for platform in check_ga_gate.PLATFORM_ARCHIVES]
        names = archives + [
            "checksums.txt",
            "checksums.txt.sigstore.json",
            f"levee-chart_{version}.tgz",
        ]
        names += [f"{archive}.sbom.json" for archive in archives]
        return names

    def test_complete_asset_set_passes(self) -> None:
        self.assertEqual(check_ga_gate.release_asset_problems(self.TAG, self._complete()), [])

    def test_missing_platform_archive_fails(self) -> None:
        names = [name for name in self._complete() if not name.endswith("windows_arm64.zip")]
        problems = check_ga_gate.release_asset_problems(self.TAG, names)
        self.assertTrue(any("windows_arm64.zip" in message for message in problems), problems)

    def test_missing_sigstore_bundle_fails(self) -> None:
        names = [name for name in self._complete() if name != "checksums.txt.sigstore.json"]
        problems = check_ga_gate.release_asset_problems(self.TAG, names)
        self.assertTrue(any("checksums.txt.sigstore.json" in message for message in problems), problems)

    def test_missing_chart_fails(self) -> None:
        names = [name for name in self._complete() if not name.startswith("levee-chart_")]
        problems = check_ga_gate.release_asset_problems(self.TAG, names)
        self.assertTrue(any("levee-chart_1.27.0.tgz" in message for message in problems), problems)

    def test_too_few_sboms_fails(self) -> None:
        names = [name for name in self._complete() if not name.endswith(".sbom.json")]
        names += ["levee_1.27.0_linux_amd64.tar.gz.sbom.json"]
        problems = check_ga_gate.release_asset_problems(self.TAG, names)
        self.assertTrue(any("SBOM" in message for message in problems), problems)

    def test_release_assets_are_version_scoped(self) -> None:
        names = self._complete()
        problems = check_ga_gate.release_asset_problems("v1.27.0-rc.6", names)
        self.assertTrue(any("levee_1.27.0-rc.6_linux_amd64.tar.gz" in message for message in problems))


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

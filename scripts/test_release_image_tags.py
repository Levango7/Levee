#!/usr/bin/env python3
"""Tests for release_image_tags.py.

The defect this guards: the release workflow pushed `:latest` for every tag,
so cutting v1.27.0-rc.1 moved `latest` off the last stable release.
"""

from __future__ import annotations

import subprocess
import sys
import unittest
from pathlib import Path

SCRIPT = Path(__file__).resolve().parent / "release_image_tags.py"


def run(ref: str) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        [sys.executable, str(SCRIPT), ref],
        capture_output=True,
        text=True,
    )


class ReleaseImageTagsTest(unittest.TestCase):
    def tags(self, ref: str) -> list[str]:
        proc = run(ref)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        return proc.stdout.splitlines()

    def test_stable_release_includes_latest(self) -> None:
        self.assertEqual(
            self.tags("v1.27.0"),
            ["ghcr.io/levango7/levee:v1.27.0", "ghcr.io/levango7/levee:latest"],
        )

    def test_patch_release_includes_latest(self) -> None:
        self.assertEqual(
            self.tags("v1.26.1"),
            ["ghcr.io/levango7/levee:v1.26.1", "ghcr.io/levango7/levee:latest"],
        )

    def test_release_candidate_does_not_move_latest(self) -> None:
        self.assertEqual(
            self.tags("v1.27.0-rc.1"),
            ["ghcr.io/levango7/levee:v1.27.0-rc.1"],
        )

    def test_other_prerelease_suffix_does_not_move_latest(self) -> None:
        self.assertEqual(
            self.tags("v1.27.0-beta.2"),
            ["ghcr.io/levango7/levee:v1.27.0-beta.2"],
        )

    def test_non_release_ref_is_rejected(self) -> None:
        for ref in ("main", "1.27.0", "v", "refs/tags/v1.27.0"):
            proc = run(ref)
            self.assertNotEqual(proc.returncode, 0, ref)
            self.assertIn("not a v* release tag", proc.stderr, ref)


if __name__ == "__main__":
    unittest.main()

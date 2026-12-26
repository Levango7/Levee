"""test_visual_baseline_gate.py — 视觉基线门的形状守卫。

视觉基线（web/visual-baseline/*.png + manifest.json）只有在**钉版渲染环境**下
才有意义：Chrome 二进制与 OS 字体栈一变，像素就可能漂。所以这套守卫钉住：

① 只有 chrome-on-ubuntu-latest 一条腿装钉版 Chrome for Testing 并运行
   visual-baseline.mjs，且运行命令显式把 CHROME_PATH 指到钉版二进制、
   VISUAL_BASELINE_REQUIRE=1（缺失不得静默跳过）；
② manifest.json 存在且记录了 chrome 版本 / UTC / 1440x900，manifest 里每个
   target 都有对应 PNG（刷新基线时漏提交一张立刻红）；
③ 脚本本身钉住时钟（FIXED_NOW）与时区（CDP setTimezoneOverride），并带
   pixelmatch 比对——删掉任何一样，像素就不再可复现。
"""

from __future__ import annotations

import json
import re
import unittest
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
CI = REPO / ".github" / "workflows" / "ci.yml"
SCRIPT = REPO / "web" / "scripts" / "visual-baseline.mjs"
BASELINE_DIR = REPO / "web" / "visual-baseline"


def _job_block(text: str, job: str) -> str:
    m = re.search(rf"^  {re.escape(job)}:\n(.*?)(?=^  [a-z][a-z0-9-]*:|\Z)", text, re.M | re.S)
    if not m:
        raise AssertionError(f"{job!r} job not found — the guard is looking at nothing")
    return m.group(0)


class VisualBaselineGateTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        cls.ci = CI.read_text(encoding="utf-8")
        cls.job = _job_block(cls.ci, "browser-check")

    def test_pinned_chrome_is_installed_only_on_the_canonical_leg(self) -> None:
        m = re.search(
            r"- name: install pinned Chrome for visual baseline\n(.*?)(?=\n      - name:|\Z)",
            self.job,
            re.S,
        )
        self.assertIsNotNone(m, "the pinned-Chrome install step is gone")
        block = m.group(1)
        self.assertIn("if: matrix.browser == 'chrome' && matrix.os == 'ubuntu-latest'", block)
        self.assertRegex(
            block,
            r"chrome-for-testing-public/(\d+\.\d+\.\d+\.\d+)/linux64/chrome-linux64\.zip",
            "the Chrome for Testing URL must pin an exact version, not a floating channel",
        )
        self.assertIn(
            "fonts-noto-cjk",
            block,
            "the ubuntu runner has no CJK fonts; without them the console's Chinese copy renders as tofu boxes in every baseline",
        )

    def test_visual_gate_runs_on_the_canonical_leg_only(self) -> None:
        self.assertIn(
            'if [ "${{ matrix.browser }}" = "chrome" ] && [ "${{ matrix.os }}" = "ubuntu-latest" ]; then',
            self.job,
            "the visual gate must be gated to the one canonical leg (chrome + ubuntu)",
        )
        self.assertIn(
            "CHROME_PATH=/tmp/chrome-for-testing/chrome-linux64/chrome VISUAL_BASELINE_REQUIRE=1 node scripts/visual-baseline.mjs",
            self.job,
            "the visual gate must run against the pinned binary and fail on missing prereqs",
        )

    def test_committed_baselines_match_the_manifest(self) -> None:
        manifest_path = BASELINE_DIR / "manifest.json"
        self.assertTrue(manifest_path.is_file(), "web/visual-baseline/manifest.json is missing")
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
        self.assertRegex(
            manifest.get("chrome_version", ""),
            r"^Chrome/\d+\.\d+\.\d+\.\d+$",
            "manifest must record the exact Chrome version the baselines were captured on",
        )
        self.assertEqual(manifest.get("timezone"), "UTC")
        self.assertEqual(manifest.get("viewport"), {"width": 1440, "height": 900})
        targets = manifest.get("targets") or []
        self.assertGreaterEqual(len(targets), 4, "too few baseline targets to be a useful gate")
        for target in targets:
            png = BASELINE_DIR / f"{target.get('name')}.png"
            self.assertTrue(png.is_file(), f"manifest names {target.get('name')!r} but {png} is missing")
            self.assertGreater(png.stat().st_size, 10_000, f"{png} is too small to be a real screenshot")

    def test_script_pins_clock_timezone_and_comparison(self) -> None:
        src = SCRIPT.read_text(encoding="utf-8")
        self.assertIn("Emulation.setTimezoneOverride", src)
        self.assertIn("FIXED_NOW", src)
        self.assertIn("pixelmatch", src)

    def test_suite_is_named_in_ci(self) -> None:
        self.assertIn(
            "test_visual_baseline_gate",
            self.ci,
            "add this suite to the release-gate named-suite list in ci.yml",
        )


if __name__ == "__main__":
    unittest.main()

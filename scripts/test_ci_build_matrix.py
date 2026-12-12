#!/usr/bin/env python3
"""test_ci_build_matrix.py — 构建矩阵的产物与 runner 分离守卫。

Why: 2026-12-11 两次 master CI 失败都不是代码错误，而是
`build (macos-latest/*)` 被 GitHub 取消：`runner_id: 0`、`steps: []`，
即从未分到 runner；`check (all jobs passed)` 因为 needs `build` 而变红。
近 40 次 CI run 中 2 次（5%）因此失败。

修法：把产物身份（`os`）与执行位置（`runner`）拆开。darwin 两腿在
ubuntu 上交叉编译——构建本来就是 CGO_ENABLED=0 的纯 Go，不用任何
macOS SDK；原生 macOS 覆盖仍由 `test (macos-latest)` 的 `go test -race`
提供。macOS runner 需求从 3 降到 1。

这里钉住：
① 六个产物（3 OS × 2 arch）一个不少，名字不变；
② build 的 darwin 腿不再占 macOS runner；
③ runs-on 用的是 matrix.runner（防止有人把它改回 matrix.os）；
④ GOOS 显式且与产物 OS 匹配；
⑤ CGO_ENABLED=0 这个交叉编译等价性的前提仍在；
⑥ test job 的原生 macOS 腿还在——不能连真实覆盖一起丢掉。

只依赖标准库：release gate 的 Python 环境没有 PyYAML，`import yaml`
会让整个测试发现阶段出错。

跑法：python scripts/test_ci_build_matrix.py
"""

from __future__ import annotations

import pathlib
import re
import unittest

REPO = pathlib.Path(__file__).resolve().parent.parent
CI_WORKFLOW = REPO / ".github" / "workflows" / "ci.yml"

EXPECTED_ARTIFACTS = {
    ("ubuntu-latest", "amd64"),
    ("ubuntu-latest", "arm64"),
    ("macos-latest", "amd64"),
    ("macos-latest", "arm64"),
    ("windows-latest", "amd64"),
    ("windows-latest", "arm64"),
}
OS_TO_GOOS = {
    "ubuntu-latest": "linux",
    "macos-latest": "darwin",
    "windows-latest": "windows",
}


def _job(text: str, name: str) -> str:
    m = re.search(
        rf"^  {re.escape(name)}:\n(.*?)(?=^  [a-z][a-z0-9-]*:|\Z)", text, re.M | re.S
    )
    if not m:
        raise AssertionError(f"the {name} job is gone — these guards look at nothing")
    return m.group(1)


def _build_legs(job: str) -> list[dict[str, str]]:
    """逐行解析 matrix.include；正则 split 会吞掉第一腿，这里不用它。"""
    legs: list[dict[str, str]] = []
    current: dict[str, str] | None = None
    in_include = False
    for line in job.splitlines():
        if not in_include:
            if re.match(r"^\s*include:\s*$", line):
                in_include = True
            continue
        # 回到 job 级缩进（runs-on / needs 等）即结束矩阵。
        if re.match(r"^    \S", line):
            break
        leg_start = re.match(r"^\s*-\s+([a-z_]+):\s*(.*)$", line)
        if leg_start:
            if current:
                legs.append(current)
            current = {leg_start.group(1): leg_start.group(2).strip().strip('"')}
            continue
        if current:
            kv = re.match(r"^\s+([a-z_]+):\s*(.*)$", line)
            if kv:
                current[kv.group(1)] = kv.group(2).strip().strip('"')
    if current:
        legs.append(current)
    if not legs:
        raise AssertionError("the build matrix include list is gone or malformed")
    return legs


class BuildMatrixTest(unittest.TestCase):
    def setUp(self) -> None:
        text = CI_WORKFLOW.read_text(encoding="utf-8")
        self.build = _job(text, "build")
        self.test = _job(text, "test")
        self.legs = _build_legs(self.build)

    def test_all_six_artifacts_survive_with_unchanged_names(self) -> None:
        actual = {(leg["os"], leg["arch"]) for leg in self.legs}
        self.assertEqual(
            actual,
            EXPECTED_ARTIFACTS,
            "the build matrix must still produce all 3 OS x 2 arch artifacts — "
            "dropping a leg to dodge a runner queue is not a fix",
        )
        self.assertIn(
            "name: levee-${{ matrix.os }}-${{ matrix.arch }}",
            self.build,
            "the artifact name must keep using matrix.os (the target), not "
            "matrix.runner (where it happened to be built)",
        )

    def test_darwin_legs_do_not_consume_macos_runners(self) -> None:
        darwin = [leg for leg in self.legs if leg["os"] == "macos-latest"]
        self.assertEqual(len(darwin), 2, "expected both darwin arch legs")
        for leg in darwin:
            self.assertEqual(
                leg.get("runner"),
                "ubuntu-latest",
                f"build (macos-latest/{leg['arch']}) must cross-compile from ubuntu; "
                "putting it back on a macOS runner reintroduces the queue failure",
            )

    def test_runs_on_uses_the_separate_runner_field(self) -> None:
        m = re.search(r"^    runs-on:\s*(.+)$", self.build, re.M)
        self.assertIsNotNone(m, "build has no runs-on line")
        self.assertEqual(
            m.group(1).strip(),
            "${{ matrix.runner }}",
            "build must run on matrix.runner — reverting to matrix.os silently "
            "undoes the cross-compile fix even if the matrix still has a runner key",
        )

    def test_goos_is_explicit_and_matches_the_artifact_os(self) -> None:
        self.assertIn(
            "GOOS: ${{ matrix.goos }}",
            self.build,
            "GOOS must be set explicitly for cross-compilation",
        )
        for leg in self.legs:
            self.assertEqual(
                leg.get("goos"),
                OS_TO_GOOS[leg["os"]],
                f"GOOS for {leg['os']}/{leg['arch']} is wrong — the binary would "
                "not match its artifact name",
            )

    def test_cross_compile_stays_static(self) -> None:
        self.assertRegex(
            self.build,
            r"CGO_ENABLED:\s*0\b",
            "CGO_ENABLED=0 is what makes a Linux-built darwin binary equivalent "
            "to one built on macOS; removing it invalidates the whole approach",
        )

    def test_native_macos_test_leg_survives(self) -> None:
        m = re.search(r"^        os:\s*\[([^\]]+)\]", self.test, re.M)
        self.assertIsNotNone(m, "the test job has no OS matrix list")
        test_os = [item.strip() for item in m.group(1).split(",")]
        self.assertIn(
            "macos-latest",
            test_os,
            "test (macos-latest) is the remaining native macOS coverage — "
            "removing it would trade away real verification for CI convenience",
        )


if __name__ == "__main__":
    unittest.main()

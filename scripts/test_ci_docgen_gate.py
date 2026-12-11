#!/usr/bin/env python3
"""test_ci_docgen_gate.py — 文档生成门禁的覆盖范围守卫。

Why: `docs regenerate check` 的 job 里，第一步 `go run ./internal/docgen -root .`
会**重写**全部四个生成目标（`README.md`、`docs/product-positioning.md`、
`docs/leveelang-spec.md`、`web/src/types/vocabulary.ts`），第二步却只
`git diff --exit-code -- docs/leveelang-spec.md`。

后果：另外三个目标可以无限漂移而 CI 全绿。实测 master `8a0e6855`：

    $ go run ./internal/docgen -check -root .
    README.md is out of date.
    docs/product-positioning.md is out of date.
    2 generated target(s) are stale.

README 声称 `internal/` 非测试代码 **132226** 行，生成器实测 **134505** 行
（漂 2279 行）；而 CI 一直绿，因为 `leveelang-spec.md` 恰好没漂。

第三步 `go run ./internal/docgen -check -root .` 也抓不到：它跑在第一步
重写**之后**，此时文件刚被改好，它永远与自己一致。门禁里真正起作用的只有
那一条 `git diff`，而它的路径过滤决定了门禁覆盖几个目标。

所以这里钉两件事：
① `git diff --exit-code` 仍然在（有人删掉整条检查时要红）；
② 它后面**不许**跟路径限定 `-- <path>`——一旦限定单文件，其余目标就重新
   变成无人看守。不加路径过滤是刻意的：将来 docgen 新增目标时，门禁自动
   覆盖，不需要再改这个 workflow。

跑法：python -m unittest discover -s scripts -p 'test_*.py'
"""

from __future__ import annotations

import pathlib
import re
import unittest

REPO = pathlib.Path(__file__).resolve().parent.parent
CI_WORKFLOW = REPO / ".github" / "workflows" / "ci.yml"
DOCGEN_GO = REPO / "internal" / "docgen" / "docgen.go"


def _docs_job(text: str) -> str:
    """`docs` job 的文本，截到下一个顶层 job 为止。"""
    m = re.search(r"^  docs:\n(.*?)(?=^  [a-z][a-z0-9-]*:|\Z)", text, re.M | re.S)
    if not m:
        raise AssertionError(
            "the docs job is gone — these guards are looking at nothing, and the "
            "generated targets have lost their only gate"
        )
    return m.group(1)


class DocgenGateTest(unittest.TestCase):
    def setUp(self) -> None:
        self.job = _docs_job(CI_WORKFLOW.read_text(encoding="utf-8"))

    def test_the_job_still_regenerates_before_diffing(self) -> None:
        # diff 的前提是先重写；这一步没了，diff 就只是在比对两次 checkout。
        self.assertRegex(
            self.job,
            r"run:\s*go run \./internal/docgen -root \.",
            "the docs job must regenerate with `docgen -root .` before diffing",
        )

    def test_the_check_mode_step_survives(self) -> None:
        # 它不是有效门禁（跑在重写之后），但它会报出哪个目标过期，是排障入口。
        self.assertRegex(
            self.job,
            r"run:\s*go run \./internal/docgen -check -root \.",
            "the `docgen -check` step is the only thing that names WHICH target is stale",
        )

    def test_the_drift_check_covers_every_generated_target(self) -> None:
        self.assertIn(
            "git diff --exit-code",
            self.job,
            "the drift check itself is gone: nothing compares the regenerated files "
            "against what was committed",
        )
        # 路径限定是本缺陷的形态本身：`-- docs/leveelang-spec.md` 让另外三个
        # 生成目标（含 web/src/types/vocabulary.ts）无人看守。
        self.assertNotRegex(
            self.job,
            r"git diff --exit-code\s+--\s*\S",
            "the drift check must not filter by path — a path filter is exactly how "
            "README.md, docs/product-positioning.md and web/src/types/vocabulary.ts "
            "drifted while CI stayed green",
        )

    def test_the_generator_still_owns_more_than_one_target(self) -> None:
        # 若将来 docgen 只剩一个目标，上面那条「不许过滤」的守卫会失去意义；
        # 这条断言让那种收缩显式地出现，而不是悄悄发生。
        text = DOCGEN_GO.read_text(encoding="utf-8")
        targets = re.findall(r'^\t\t\tname:\s+"([^"]+)"', text, re.M)
        self.assertGreaterEqual(
            len(targets),
            4,
            f"docgen used to own 4 targets, found {targets} — if this shrank on purpose, "
            "revisit whether the unfiltered diff is still the right gate",
        )


if __name__ == "__main__":
    unittest.main()

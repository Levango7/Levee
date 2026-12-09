#!/usr/bin/env python3
"""test_ci_browser_shots.py — 浏览器检查截图上传的结构守卫。

Why: 截图是 browser-check 在 windows-latest 上偶发失败时**唯一的视觉证据**
（`docs/repro-probes.md` 把失败分成 A/B 两模式，两者的定性都要看图）。
上传步骤 `e447336`（2026-10-23）为此加了 `if: always()`、按引擎与 OS 命名、
并写了八行注释解释「截图是 job 失败原因的唯一视觉记录」。

但这套机制从上线起一张也没传上去过。实测 run 48063675179（2026-12-08，
chrome on windows-latest）的上传步骤日志：

    include-hidden-files: false
    No files were found with the provided path: web/.browser-shots.
    No artifacts will be uploaded.

而同一份日志里 `browser-check.mjs` 已经打印了
`screenshot: .browser-shots/settle-timeout_changes_run_1004.png`——文件在盘上，
只是 `path` 是一个**点目录**，而 `actions/upload-artifact` v7 的
`include-hidden-files` 默认 `false`，于是整个目录被排除在选取之外。步骤还报
success，因为 `if-no-files-found: ignore` 把「一个文件都没选中」当作正常情况。

所以这里钉三件事，缺一条机制就会再次静默失效：
① `--shots` 仍然被传（不传就根本没有文件可传）；
② `SHOT_DIR` 解析后与上传 `path` 指向同一目录——这两个值分别写在两个 step
   里，靠人记着它们相等；
③ `path` 只要含点开头的路径段，`include-hidden-files: true` 就必须显式写着
   ——依赖默认值等于依赖它明天不变。

跑法：python -m unittest discover -s scripts -p 'test_*.py'
"""

from __future__ import annotations

import pathlib
import re
import unittest

REPO = pathlib.Path(__file__).resolve().parent.parent
CI_WORKFLOW = REPO / ".github" / "workflows" / "ci.yml"

UPLOAD_STEP = "upload browser-check screenshots"


def _browser_check_job(text: str) -> str:
    """`browser-check` job 的文本，截到下一个顶层 job 为止。"""
    m = re.search(r"^  browser-check:\n(.*?)(?=^  [a-z][a-z0-9-]*:|\Z)", text, re.M | re.S)
    if not m:
        raise AssertionError("the browser-check job is gone — these guards are looking at nothing")
    return m.group(1)


def _upload_block(job: str) -> str:
    """上传步骤的 `with:` 段，截到下一个 step 或 job 结束。"""
    m = re.search(
        r"- name: " + re.escape(UPLOAD_STEP) + r"\n(.*?)(?=\n      - name:|\n  [a-z]|\Z)",
        job,
        re.S,
    )
    if not m:
        raise AssertionError(
            "the screenshot upload step is gone: the settle-timeout screenshot dies "
            "with the runner, which is the only visual record of a windows-only flake"
        )
    return m.group(1)


def _one(pattern: str, block: str, what: str) -> str:
    m = re.search(pattern, block, re.M)
    if not m:
        raise AssertionError(f"{what} not found — the shape these guards pin has moved")
    return m.group(1).strip()


def _is_hidden(path: str) -> bool:
    """任一路径段以点开头即视为隐藏。不用 strip('.')——那是字符集剥离，会误伤。"""
    return any(seg.startswith(".") for seg in path.split("/") if seg)


class BrowserShotsUploadTest(unittest.TestCase):
    def setUp(self) -> None:
        self.job = _browser_check_job(CI_WORKFLOW.read_text(encoding="utf-8"))
        self.upload = _upload_block(self.job)

    def test_the_check_still_asks_for_screenshots(self) -> None:
        # 没有 --shots，`if (SHOTS)` 分支整段不执行，上传步骤再怎么配都是空的。
        self.assertIn("--shots", self.job,
                      "browser-check must run with --shots, otherwise no file is ever written")

    def test_shot_dir_and_upload_path_resolve_to_the_same_directory(self) -> None:
        """SHOT_DIR 是相对 job 的 working-directory 的；path 是相对仓库根的。

        两个值写在不同 step 里，谁都不知道对方——这正是这类错配能活 47 天的原因。
        """
        workdir = _one(r"^\s+working-directory:\s*(\S+)\s*$", self.job,
                       "the job's working-directory")
        shot_dir = _one(r"SHOT_DIR=(\S+)", self.job, "SHOT_DIR")
        upload_path = _one(r"^\s+path:\s*(\S+)\s*$", self.upload, "the upload path")

        resolved = shot_dir if shot_dir.startswith("/") else f"{workdir.rstrip('/')}/{shot_dir}"
        self.assertEqual(
            resolved.rstrip("/"), upload_path.rstrip("/"),
            f"SHOT_DIR resolves to {resolved!r} but the upload step selects "
            f"{upload_path!r}; the screenshots would be written where nothing uploads them",
        )

    def test_hidden_directories_are_explicitly_included(self) -> None:
        """点目录必须显式 `include-hidden-files: true`。

        实测：upload-artifact v7 默认 `false`，于是 `web/.browser-shots` 被整个
        排除，日志写 `No files were found with the provided path`，而步骤仍是
        success（`if-no-files-found: ignore` 吞掉了空选择）。
        """
        upload_path = _one(r"^\s+path:\s*(\S+)\s*$", self.upload, "the upload path")
        if not _is_hidden(upload_path):
            self.skipTest(f"{upload_path!r} is not a hidden path; the flag is not load-bearing")
        flag = _one(r"^\s+include-hidden-files:\s*(\S+)\s*$", self.upload,
                    "include-hidden-files")
        self.assertEqual(
            flag.lower(), "true",
            f"path {upload_path!r} starts with a dot but include-hidden-files is "
            f"{flag!r}; upload-artifact would select zero files and still report success",
        )

    def test_the_upload_runs_even_when_the_job_fails(self) -> None:
        # 只在成功时上传 = 失败时永远没有证据，而这正是要截图的时刻。
        self.assertIn("if: always()", self.upload,
                      "the upload must run with `if: always()`, not on success only")


if __name__ == "__main__":
    unittest.main()

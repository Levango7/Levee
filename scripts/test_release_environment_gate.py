"""release.yml 的发布门禁：发布 job 必须挂在受保护的 `release` environment 后面。

切 tag 是 Release workflow 唯一的入口；没有 environment 门时，误推或被盗的
push 会立刻发布并签名。仓库侧设置（environment `release`：required reviewer
= 仓库所有者，deployment branch policy 只放行匹配 `v*` 的 tag）是外部状态，
本套件钉住 workflow 侧，使这层门禁不能被一次 workflow 修改悄悄绕开：

- goreleaser（发布 Release + 签名 checksums 的 job）声明 `environment: release`；
- chart 与 image 都在 goreleaser 之后运行（`needs: goreleaser`），所以一次
  审批就覆盖整条发布路径。
"""

import re
import unittest
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
RELEASE_WF = REPO / ".github" / "workflows" / "release.yml"
CI_WF = REPO / ".github" / "workflows" / "ci.yml"


def _job_block(text: str, job: str) -> str:
    m = re.search(rf"^  {re.escape(job)}:\n", text, re.M)
    assert m, f"{job!r} job not found"
    nxt = re.search(r"^  [A-Za-z][A-Za-z0-9_-]*:\n", text[m.end():], re.M)
    end = m.end() + (nxt.start() if nxt else len(text[m.end():]))
    return text[m.start():end]


class ReleaseEnvironmentGate(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.release = RELEASE_WF.read_text(encoding="utf-8")

    def test_goreleaser_runs_behind_release_environment(self):
        block = _job_block(self.release, "goreleaser")
        self.assertRegex(
            block,
            r"(?m)^    environment:\s*release\s*$",
            "goreleaser must declare `environment: release` so a tag push waits for the required reviewer",
        )

    def test_chart_runs_after_goreleaser(self):
        block = _job_block(self.release, "chart")
        self.assertRegex(
            block,
            r"(?m)^    needs:\s*goreleaser\s*$",
            "chart must need goreleaser so the environment approval gates it too",
        )

    def test_image_runs_after_goreleaser(self):
        block = _job_block(self.release, "image")
        self.assertRegex(
            block,
            r"(?m)^    needs:\s*goreleaser\s*$",
            "image must need goreleaser so the environment approval gates the image push too",
        )

    def test_suite_is_named_in_ci(self):
        ci = CI_WF.read_text(encoding="utf-8")
        self.assertIn(
            "test_release_environment_gate",
            ci,
            "add this suite to the release-gate named-suite list in ci.yml",
        )


if __name__ == "__main__":
    unittest.main()

"""Tests for scripts/check_scope_freeze.py and its docs / CI wiring.

The checker is a policy speed bump, not a classifier of intent. These tests
pin what it can actually decide: a path is in a frozen area or it is not, and
a frozen touch needs the approval label unless the caller asked for advisory
output. The docs / CI assertions keep the mapping and the wiring from drifting
away from the script.
"""

from __future__ import annotations

import contextlib
import importlib.util
import io
import tempfile
import unittest
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent


def _load(name: str, path: Path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)  # type: ignore[union-attr]
    return module


scope = _load("check_scope_freeze", REPO / "scripts" / "check_scope_freeze.py")


def run_main(argv):
    out, err = io.StringIO(), io.StringIO()
    with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
        rc = scope.main(argv)
    return rc, out.getvalue(), err.getvalue()


class ClassifyTests(unittest.TestCase):
    def test_known_frozen_paths(self):
        self.assertEqual(scope.classify("internal/cluster/node.go"), "platformization")
        self.assertEqual(scope.classify("internal/executor/modules/pkg/install.go"), "cross-asset")
        self.assertEqual(scope.classify("web/src/views/Home.vue"), "console-redesign")
        self.assertEqual(scope.classify("internal/chatops/bot.go"), "frozen-interactions")
        self.assertEqual(scope.classify("internal/agent/x.go"), "ai-governance")

    def test_wedge_and_docs_are_not_frozen(self):
        for path in (
            "internal/audit/record.go",
            "internal/executor/modules/mysql/query.go",
            "internal/executor/modules/pg/query.go",
            "docs/scope-freeze.md",
            "README.md",
            "CHANGELOG.md",
            "internal/grpc/change_service_lifecycle.go",
        ):
            self.assertIsNone(scope.classify(path), path)

    def test_web_test_and_fixture_paths_are_not_frozen(self):
        # docs/scope-freeze.md §2 promises tests need no extra approval; mount
        # specs, the jsdom harness, the browser/visual check scripts and the
        # visual baseline fixtures do not change what the console renders.
        for path in (
            "web/src/test/mount.ts",
            "web/src/test/mount.spec.ts",
            "web/src/views/ConversationView.mount.spec.ts",
            "web/src/components/StatusTag.spec.ts",
            "web/visual-baseline/changes.png",
            "web/visual-baseline/manifest.json",
            "web/scripts/visual-baseline.mjs",
            "web/scripts/browser-check.mjs",
            "web/.browser-shots/visual/changes.png",
        ):
            self.assertIsNone(scope.classify(path), path)

    def test_web_product_paths_stay_frozen(self):
        # The exemption must not leak into actual console surface: views,
        # components, app bootstrap, package manifests and the embedded dist
        # still need the owner's acknowledgement.
        for path in (
            "web/src/views/ConversationView.vue",
            "web/src/components/StatusTag.vue",
            "web/src/main.ts",
            "web/src/styles/index.css",
            "web/package.json",
            "web/package-lock.json",
            "web/vite.config.ts",
            "internal/web/dist/assets/index-abc.js",
            "internal/web/server.go",
        ):
            self.assertEqual(scope.classify(path), "console-redesign", path)

    def test_prefix_must_be_a_directory_boundary(self):
        # "internal/clusterx/" is not "internal/cluster/".
        self.assertIsNone(scope.classify("internal/clusterx/node.go"))
        self.assertIsNone(scope.classify("internal/plugins_extra/x.go"))

    def test_windows_slashes_and_leading_dot_slash(self):
        self.assertEqual(scope.classify(".\\internal\\tenant\\store.go"), "platformization")
        self.assertEqual(scope.classify("./web/src/main.ts"), "console-redesign")


class MainTests(unittest.TestCase):
    def _files(self, text: str) -> str:
        handle = tempfile.NamedTemporaryFile("w", suffix=".txt", delete=False, encoding="utf-8")
        handle.write(text)
        handle.close()
        self.addCleanup(lambda: Path(handle.name).unlink(missing_ok=True))
        return handle.name

    def test_unapproved_frozen_touch_exits_1(self):
        path = self._files("internal/cluster/node.go\ninternal/audit/record.go\n")
        rc, out, err = run_main(["--files-from", path])
        self.assertEqual(rc, 1)
        self.assertIn("platformization", out)
        self.assertIn("internal/cluster/node.go", out)
        self.assertIn("scope-freeze-approved", err)

    def test_approval_label_acknowledges(self):
        path = self._files("internal/cluster/node.go\n")
        rc, out, _ = run_main(["--files-from", path, "--labels", "kind/bug,scope-freeze-approved"])
        self.assertEqual(rc, 0)
        self.assertIn("ACKNOWLEDGED", out)

    def test_advisory_reports_but_passes(self):
        path = self._files("web/src/main.ts\n")
        rc, out, _ = run_main(["--files-from", path, "--advisory"])
        self.assertEqual(rc, 0)
        self.assertIn("console-redesign", out)

    def test_no_frozen_paths_passes(self):
        path = self._files("internal/audit/record.go\ndocs/x.md\n")
        rc, out, _ = run_main(["--files-from", path])
        self.assertEqual(rc, 0)
        self.assertIn("PASSED", out)

    def test_list_prints_every_area(self):
        rc, out, _ = run_main(["--list"])
        self.assertEqual(rc, 0)
        for area_id, _title, _prefixes in scope.FROZEN_AREAS:
            self.assertIn(area_id, out)

    def test_missing_files_from_is_an_error_not_a_pass(self):
        rc, _out, err = run_main(["--files-from", str(REPO / "definitely-not-a-file")])
        self.assertEqual(rc, 2)
        self.assertIn("ERROR", err)


class WiringTests(unittest.TestCase):
    def test_docs_list_every_area_and_the_label(self):
        text = (REPO / "docs" / "scope-freeze.md").read_text(encoding="utf-8")
        for area_id, _title, _prefixes in scope.FROZEN_AREAS:
            self.assertIn(area_id, text)
        self.assertIn("check_scope_freeze.py", text)
        self.assertIn(scope.FREEZE_LABEL, text)

    def test_ci_runs_the_checker_on_pull_requests(self):
        ci = (REPO / ".github" / "workflows" / "ci.yml").read_text(encoding="utf-8")
        self.assertIn("check_scope_freeze.py", ci)
        self.assertIn(scope.FREEZE_LABEL, ci)
        self.assertIn("github.event.pull_request.base.sha", ci)

    def test_pr_template_points_at_the_freeze(self):
        template = REPO / ".github" / "PULL_REQUEST_TEMPLATE.md"
        self.assertTrue(template.exists(), "PR template must exist for the freeze acknowledgement")
        text = template.read_text(encoding="utf-8")
        self.assertIn(scope.FREEZE_LABEL, text)
        self.assertIn("scope-freeze.md", text)


if __name__ == "__main__":
    unittest.main()

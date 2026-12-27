"""Guards for scripts/package_release_chart.py.

The chart artifact attached to a release must carry the tag it is named after:
release.yml's chart job runs at tag time, before the finalize commit bumps
Chart.yaml appVersion / values.yaml image.tag, so packaging the repo chart
verbatim attached the previous release's chart (rc.6 had to clobber it after
finalize). These tests pin the pure preparation step and the workflow wiring.
"""

from __future__ import annotations

import sys
import tempfile
import unittest
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(REPO / "scripts"))

import package_release_chart  # noqa: E402


def _write_fixture(root: Path, *, app_version: str = "1.0.0", image_tag: str = "v1.0.0") -> Path:
    chart = root / "deploy" / "helm" / "levee"
    chart.mkdir(parents=True)
    (chart / "Chart.yaml").write_text(
        "apiVersion: v2\n"
        "name: levee\n"
        "type: application\n"
        f'appVersion: "{app_version}"\n'
        "version: 0.1.0\n",
        encoding="utf-8",
    )
    (chart / "values.yaml").write_text(
        "image:\n"
        "  repository: ghcr.io/levango7/levee\n"
        f'  tag: "{image_tag}"\n'
        "  pullPolicy: IfNotPresent\n"
        "other:\n"
        '  tag: "keep-me"\n',
        encoding="utf-8",
    )
    return chart


class PrepareChartDirTest(unittest.TestCase):
    def test_rewrites_app_version_and_image_tag_in_a_copy(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            chart = _write_fixture(root)
            dest = root / "out"
            dest.mkdir()
            prepared = package_release_chart.prepare_chart_dir(chart, "v1.27.0-rc.7", dest)
            chart_text = (prepared / "Chart.yaml").read_text(encoding="utf-8")
            values_text = (prepared / "values.yaml").read_text(encoding="utf-8")
            self.assertIn('appVersion: "1.27.0-rc.7"', chart_text)
            self.assertIn('  tag: "v1.27.0-rc.7"', values_text)
            self.assertIn('  tag: "keep-me"', values_text, "only the image tag line may change")
            # The source chart is untouched.
            self.assertIn('appVersion: "1.0.0"', (chart / "Chart.yaml").read_text(encoding="utf-8"))
            self.assertIn('  tag: "v1.0.0"', (chart / "values.yaml").read_text(encoding="utf-8"))

    def test_accepts_tag_without_v_prefix(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            chart = _write_fixture(root)
            dest = root / "out"
            dest.mkdir()
            prepared = package_release_chart.prepare_chart_dir(chart, "1.27.0", dest)
            self.assertIn('appVersion: "1.27.0"', (prepared / "Chart.yaml").read_text(encoding="utf-8"))
            self.assertIn('  tag: "v1.27.0"', (prepared / "values.yaml").read_text(encoding="utf-8"))

    def test_rejects_non_version_tag(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            chart = _write_fixture(root)
            dest = root / "out"
            dest.mkdir()
            with self.assertRaises(ValueError):
                package_release_chart.prepare_chart_dir(chart, "latest", dest)

    def test_rejects_chart_without_app_version(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            chart = _write_fixture(root)
            (chart / "Chart.yaml").write_text("apiVersion: v2\nname: levee\n", encoding="utf-8")
            dest = root / "out"
            dest.mkdir()
            with self.assertRaises(ValueError):
                package_release_chart.prepare_chart_dir(chart, "v1.2.3", dest)

    def test_rejects_values_with_multiple_tag_lines(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            chart = _write_fixture(root)
            (chart / "values.yaml").write_text(
                'image:\n  tag: "v1.0.0"\n  extra:\n    tag: "v0.9.0"\n', encoding="utf-8"
            )
            dest = root / "out"
            dest.mkdir()
            with self.assertRaises(ValueError):
                package_release_chart.prepare_chart_dir(chart, "v1.2.3", dest)

    def test_rejects_values_without_image_block(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            chart = _write_fixture(root)
            (chart / "values.yaml").write_text('other:\n  tag: "v1.0.0"\n', encoding="utf-8")
            dest = root / "out"
            dest.mkdir()
            with self.assertRaises(ValueError):
                package_release_chart.prepare_chart_dir(chart, "v1.2.3", dest)

    def test_real_repo_chart_is_rewritable(self) -> None:
        self.assertTrue(package_release_chart.CHART_DIR.is_dir())
        with tempfile.TemporaryDirectory() as tmp:
            dest = Path(tmp)
            prepared = package_release_chart.prepare_chart_dir(
                package_release_chart.CHART_DIR, "v9.9.9-rc.1", dest
            )
            self.assertIn('appVersion: "9.9.9-rc.1"', (prepared / "Chart.yaml").read_text(encoding="utf-8"))
            self.assertIn('  tag: "v9.9.9-rc.1"', (prepared / "values.yaml").read_text(encoding="utf-8"))


class ReleaseWorkflowWiringTest(unittest.TestCase):
    def test_chart_job_packages_through_the_tag_overlay_script(self) -> None:
        release = (REPO / ".github" / "workflows" / "release.yml").read_text(encoding="utf-8")
        self.assertIn("scripts/package_release_chart.py", release)
        self.assertNotIn("helm package deploy/helm/levee --destination dist", release,
                         "packaging the repo chart verbatim attaches the previous release's chart")

    def test_suite_is_named_in_ci(self) -> None:
        ci = (REPO / ".github" / "workflows" / "ci.yml").read_text(encoding="utf-8")
        self.assertIn("test_package_release_chart", ci)


if __name__ == "__main__":
    unittest.main()

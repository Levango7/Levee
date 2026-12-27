#!/usr/bin/env python3
"""package_release_chart.py — build the Helm chart artifact for a release tag.

Why this exists: release.yml's `chart` job runs on the tag push, BEFORE the
post-tag finalize commit bumps `deploy/helm/levee/Chart.yaml` appVersion and
`values.yaml` image.tag (that bump cannot happen earlier:
`scripts/check_release_versions.py` rules 2a/2b require the referenced tag to
already exist on origin). Packaging the repo chart verbatim therefore emitted
the PREVIOUS release's chart under the new tag's filename — rc.6 had to rebuild
it from master after finalize and `gh release upload --clobber` the published
release asset, which mutates an immutable artifact.

This script copies the chart, rewrites `appVersion` and the image `tag` to the
tag being released, and packages the copy. The packaged chart then matches the
version the finalize commit will set, without touching the repo tree.

Usage:
    python scripts/package_release_chart.py --tag v1.27.0-rc.7 --out dist

Exit codes: 0 = ok; 1 = helm packaging failed; 2 = usage / chart preparation error.
"""
from __future__ import annotations

import argparse
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
CHART_DIR = REPO / "deploy" / "helm" / "levee"

_VERSION_RE = re.compile(r"^\d+\.\d+\.\d+(?:[-.][0-9A-Za-z.-]+)?$")
_APPVERSION_RE = re.compile(r'(?m)^appVersion:\s*"[^"]*"\s*$')
_IMAGE_HEADER_RE = re.compile(r"^image:\s*$")
_IMAGE_TAG_LINE_RE = re.compile(r'^(\s+tag:\s*)"[^"]*"\s*$')


def _rewrite_image_tag(text: str, version: str) -> str:
    """Rewrite the `tag:` line inside the top-level `image:` block only.

    values.yaml may carry other `tag:` keys elsewhere; anchoring to the image
    block keeps those byte-identical (and fails if the block shape is gone).
    """
    out: list[str] = []
    in_image = False
    replaced = 0
    for line in text.splitlines():
        if in_image and line and not line[0].isspace():
            in_image = False
        if in_image:
            match = _IMAGE_TAG_LINE_RE.match(line)
            if match:
                if replaced:
                    raise ValueError("multiple image tag lines under image:")
                line = f'{match.group(1)}"v{version}"'
                replaced += 1
        if _IMAGE_HEADER_RE.match(line):
            in_image = True
        out.append(line)
    if replaced != 1:
        raise ValueError(f"expected exactly one image tag line under image:, found {replaced}")
    return "\n".join(out) + ("\n" if text.endswith("\n") else "")


def prepare_chart_dir(chart_dir: Path, tag: str, dest: Path) -> Path:
    """Copy chart_dir into dest/levee with appVersion and image.tag set to tag."""
    version = tag[1:] if tag.startswith("v") else tag
    if not _VERSION_RE.match(version):
        raise ValueError(f"tag {tag!r} is not a vX.Y.Z[-pre] tag")
    target = dest / "levee"
    if target.exists():
        shutil.rmtree(target)
    shutil.copytree(chart_dir, target)

    chart_yaml = target / "Chart.yaml"
    text = chart_yaml.read_text(encoding="utf-8")
    new_text, app_count = _APPVERSION_RE.subn(f'appVersion: "{version}"', text)
    if app_count != 1:
        raise ValueError(f"expected exactly one appVersion line in {chart_yaml}, found {app_count}")
    chart_yaml.write_text(new_text, encoding="utf-8", newline="\n")

    values_yaml = target / "values.yaml"
    vtext = values_yaml.read_text(encoding="utf-8")
    values_yaml.write_text(_rewrite_image_tag(vtext, version), encoding="utf-8", newline="\n")
    return target


def package_release_chart(tag: str, out_dir: Path, chart_dir: Path | None = None) -> Path:
    """Package the tag-overlaid chart into out_dir as levee-chart_<version>.tgz."""
    version = tag[1:] if tag.startswith("v") else tag
    chart = Path(chart_dir) if chart_dir else CHART_DIR
    out = Path(out_dir)
    out.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="levee-chart-") as tmp:
        root = Path(tmp)
        prepared = prepare_chart_dir(chart, tag, root)
        pkg_dir = root / "pkg"
        pkg_dir.mkdir()
        try:
            proc = subprocess.run(
                ["helm", "package", str(prepared), "--destination", str(pkg_dir)],
                capture_output=True,
                text=True,
                check=False,
            )
        except FileNotFoundError as exc:
            raise RuntimeError("helm not found on PATH") from exc
        if proc.returncode != 0:
            raise RuntimeError(f"helm package failed: {proc.stderr.strip() or proc.stdout.strip()}")
        packages = list(pkg_dir.glob("*.tgz"))
        if len(packages) != 1:
            raise RuntimeError(f"helm package produced {len(packages)} archives, expected 1")
        asset = out / f"levee-chart_{version}.tgz"
        shutil.copyfile(packages[0], asset)
        return asset


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Package the release Helm chart for a tag.")
    parser.add_argument("--tag", required=True, help="release tag, e.g. v1.27.0-rc.7")
    parser.add_argument("--out", required=True, help="output directory for levee-chart_<version>.tgz")
    parser.add_argument("--chart", help="chart directory (default: deploy/helm/levee)")
    args = parser.parse_args(argv)
    try:
        asset = package_release_chart(args.tag, Path(args.out), Path(args.chart) if args.chart else None)
    except (ValueError, OSError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 2
    except RuntimeError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    print(asset)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

#!/usr/bin/env python3
"""Compute the GHCR tags for a release ref.

`latest` must keep pointing at the newest STABLE release. A prerelease tag
(any ref containing '-', e.g. v1.27.0-rc.1) publishes only its exact version
tag; moving `latest` to an RC would silently hand `docker pull ...:latest`
users a release candidate.

Usage: release_image_tags.py <ref>   (one tag per line on stdout)
"""

from __future__ import annotations

import re
import sys

IMAGE = "ghcr.io/levango7/levee"
RELEASE_REF = re.compile(r"^v[0-9][0-9A-Za-z._-]*$")


def tags_for(ref: str) -> list[str]:
    if not RELEASE_REF.match(ref):
        raise SystemExit(f"not a v* release tag: {ref!r}")
    tags = [f"{IMAGE}:{ref}"]
    if "-" not in ref:
        tags.append(f"{IMAGE}:latest")
    return tags


def main(argv: list[str]) -> int:
    if len(argv) != 2:
        print("usage: release_image_tags.py <ref>", file=sys.stderr)
        return 2
    for tag in tags_for(argv[1]):
        print(tag)
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))

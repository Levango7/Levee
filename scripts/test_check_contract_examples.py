"""Tests for scripts/check_contract_examples.py.

The checker is the only executable gate over contracts/ai-change/v1: it
validates every committed example against its schema and recomputes the
documented digests. These tests pin both directions — the repository contract
passes, and a broken schema/example/digest fails closed instead of printing
PASS.
"""

from __future__ import annotations

import importlib.util
import io
import json
import shutil
import tempfile
import unittest
from contextlib import redirect_stdout
from pathlib import Path

SCRIPT = Path(__file__).resolve().parent / "check_contract_examples.py"
CONTRACT = Path(__file__).resolve().parent.parent / "contracts" / "ai-change" / "v1"


def load_checker():
    spec = importlib.util.spec_from_file_location("check_contract_examples_under_test", SCRIPT)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class ContractExamplesCheckerTest(unittest.TestCase):
    def test_repository_contract_passes(self) -> None:
        checker = load_checker()
        buf = io.StringIO()
        with redirect_stdout(buf):
            rc = checker.main()
        self.assertEqual(rc, 0, buf.getvalue())
        self.assertIn("PASS: every example satisfies its schema", buf.getvalue())

    def test_broken_example_fails_closed(self) -> None:
        checker = load_checker()
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp) / "v1"
            shutil.copytree(CONTRACT, work)
            example = work / "examples" / "change-proposal.json"
            document = json.loads(example.read_text(encoding="utf-8"))
            document["unexpected_extra_field"] = True  # additionalProperties: false
            example.write_text(json.dumps(document), encoding="utf-8")
            checker.CONTRACT = work
            buf = io.StringIO()
            with redirect_stdout(buf):
                rc = checker.main()
        self.assertEqual(rc, 1)
        self.assertIn("FAIL", buf.getvalue())

    def test_broken_digest_fails_closed(self) -> None:
        checker = load_checker()
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp) / "v1"
            shutil.copytree(CONTRACT, work)
            example = work / "examples" / "change-resolution.json"
            document = json.loads(example.read_text(encoding="utf-8"))
            document["content_digest"]["value"] = "0" * 64
            example.write_text(json.dumps(document), encoding="utf-8")
            checker.CONTRACT = work
            buf = io.StringIO()
            with redirect_stdout(buf):
                rc = checker.main()
        self.assertEqual(rc, 1)
        self.assertIn("content_digest", buf.getvalue())


if __name__ == "__main__":
    unittest.main()

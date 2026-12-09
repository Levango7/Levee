"""Guards for scripts/check_doc_declarations.py.

Every detector gets a damaged fixture and a satisfied one: a gate whose only
test is "the repo passes" would also pass if the extraction regexes stopped
matching anything. The CI-wiring tests exist for the same reason — an
uninvoked checker, or a suite dropped from the discovery allow-list, fails
silently by definition.
"""

import importlib.util
import tempfile
import unittest
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
CI_WF = REPO / ".github" / "workflows" / "ci.yml"
SUITE_NAME = "test_check_doc_declarations"


def _load(name: str, path: Path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)  # type: ignore[union-attr]
    return module


decl = _load("check_doc_declarations", REPO / "scripts" / "check_doc_declarations.py")


def write(root: Path, rel: str, text: str) -> None:
    path = root / rel
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")


class LiteralClaimTest(unittest.TestCase):
    def test_absent_claim_flags_the_needle_when_it_comes_back(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            write(root, "doc.md", "run `levee doctor` after install\n")
            claims = (decl.LiteralClaim("doc.md", "levee doctor", "absent", "not a real command"),)
            problems = decl.check_literals(root, claims)
            self.assertEqual(1, len(problems))
            self.assertIn("levee doctor", problems[0])

    def test_present_claim_flags_the_needle_when_it_disappears(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            write(root, "doc.md", "nothing relevant here\n")
            claims = (decl.LiteralClaim("doc.md", "audit-archive.jsonl", "present", "archive is outside the db backup"),)
            problems = decl.check_literals(root, claims)
            self.assertEqual(1, len(problems))
            self.assertIn("audit-archive.jsonl", problems[0])

    def test_satisfied_literals_produce_no_problem(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            write(root, "doc.md", "levee system doctor\naudit-archive.jsonl\n")
            claims = (
                decl.LiteralClaim("doc.md", "levee doctor", "absent", "not a real command"),
                decl.LiteralClaim("doc.md", "audit-archive.jsonl", "present", "archive is outside the db backup"),
            )
            self.assertEqual([], decl.check_literals(root, claims))

    def test_unreadable_file_is_a_failure_not_a_pass(self):
        with tempfile.TemporaryDirectory() as tmp:
            claims = (decl.LiteralClaim("missing.md", "x", "present", "must exist"),)
            problems = decl.check_literals(Path(tmp), claims)
            self.assertEqual(1, len(problems))
            self.assertIn("unreadable", problems[0])


class CountClaimTest(unittest.TestCase):
    def source(self, minimum=2):
        return decl.CountSource("rules", ("src/*.go",), r'"(R-\d{2})"', minimum, "fixture rules")

    def claim(self):
        return decl.CountClaim("rules", "doc.md", r"(\d+) 条规则", "fixture count")

    def test_mismatch_between_doc_and_source_is_flagged(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            write(root, "src/rules.go", 'var a = "R-01"\nvar b = "R-02"\n')
            write(root, "doc.md", "共 3 条规则\n")
            problems = decl.check_counts(root, (self.source(),), (self.claim(),))
            self.assertEqual(1, len(problems))
            self.assertIn("declares 3", problems[0])
            self.assertIn("has 2", problems[0])

    def test_matching_count_passes(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            write(root, "src/rules.go", 'var a = "R-01"\nvar b = "R-02"\n')
            write(root, "doc.md", "共 2 条规则\n")
            self.assertEqual([], decl.check_counts(root, (self.source(),), (self.claim(),)))

    def test_source_that_stops_matching_fails_closed(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            write(root, "src/rules.go", "var a = 1\n")
            write(root, "doc.md", "共 0 条规则\n")
            problems = decl.check_counts(root, (self.source(),), (self.claim(),))
            self.assertTrue(any("extraction pattern" in p for p in problems), problems)

    def test_doc_wording_that_vanishes_is_a_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            write(root, "src/rules.go", 'var a = "R-01"\nvar b = "R-02"\n')
            write(root, "doc.md", "规则数量见代码\n")
            problems = decl.check_counts(root, (self.source(),), (self.claim(),))
            self.assertEqual(1, len(problems))
            self.assertIn("no count matches", problems[0])

    def test_test_files_are_not_counted_as_source(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            write(root, "src/rules.go", 'var a = "R-01"\n')
            write(root, "src/rules_test.go", 'var b = "R-02"\nvar c = "R-03"\n')
            write(root, "doc.md", "共 1 条规则\n")
            problems = decl.check_counts(root, (self.source(minimum=1),), (self.claim(),))
            self.assertEqual([], problems, problems)


class RepositoryAndCIWiringTest(unittest.TestCase):
    def test_repository_declarations_hold(self):
        self.assertEqual(0, decl.main(["--root", str(REPO)]))

    def test_suite_is_listed_in_ci(self):
        self.assertIn(SUITE_NAME, CI_WF.read_text(encoding="utf-8"))

    def test_checker_is_invoked_in_ci(self):
        self.assertIn("scripts/check_doc_declarations.py", CI_WF.read_text(encoding="utf-8"))


if __name__ == "__main__":
    unittest.main()

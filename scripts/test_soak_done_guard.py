"""Guard the completed-soak guard: the unit must skip a done run on boot."""

from pathlib import Path
import unittest

ROOT = Path(__file__).resolve().parents[1]
UNIT = ROOT / "deploy" / "soak" / "levee-soak-72h.service"
GUARD = ROOT / "deploy" / "soak" / "levee-soak-guard.sh"
ARCHIVE = ROOT / "deploy" / "soak" / "levee-soak-archive.sh"


class SoakDoneGuardTest(unittest.TestCase):
    def test_unit_runs_guard_before_start(self):
        text = UNIT.read_text(encoding="utf-8")
        condition = "ExecCondition=/usr/local/bin/levee-soak-guard /root/levee-soak/state.json"
        self.assertIn(condition, text)
        self.assertLess(text.index(condition), text.index("ExecStart="))
        self.assertIn("OnSuccess=levee-soak-72h-archive.service", text)

    def test_guard_skips_only_done_true(self):
        text = GUARD.read_text(encoding="utf-8")
        self.assertIn('state="${1:-/root/levee-soak/state.json}"', text)
        self.assertIn('[ -f "$state" ] || exit 0', text)
        self.assertIn('grep -Eq \'"done"[[:space:]]*:[[:space:]]*true\' "$state"', text)
        self.assertIn("exit 1", text)
        self.assertIn("exit 0", text)

    def test_archive_is_idempotent_per_started_at(self):
        text = ARCHIVE.read_text(encoding="utf-8")
        self.assertIn('"started_at"', text)
        self.assertIn('MARKER="$SRC/.archived-$RUN_KEY"', text)
        self.assertIn('if [ -f "$MARKER" ]; then', text)
        self.assertIn('already archived; skipping', text)
        self.assertLess(text.index('if [ -f "$MARKER" ]'), text.index('mkdir -p "$LOCAL"'))
        self.assertGreater(text.index('> "$MARKER"'), text.index('cp "$LOCAL/summary.json"'))


if __name__ == "__main__":
    unittest.main()

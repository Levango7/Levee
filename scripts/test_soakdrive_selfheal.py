#!/usr/bin/env python3
"""Tests for the A-5 soak driver's self-heal (deploy/lab/container-lab/soakdrive.py).

The self-heal exists because of the 2026-12-31 incident: the worker container
was left exited after a docker/WSL restart (dispatch then put every run on
node-b, so each round's wait_dispatched(node-a) timed out), and a
run_assignment row stayed `executing` while its run stayed `approved`, which
pinned node-a's dispatch load and kept dispatch on node-b (160 churned rounds).

Both repairs are docker/SQL side effects; these tests pin the decisions
without touching a cluster.
"""

from __future__ import annotations

import os
import sys
import unittest

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
LAB = os.path.join(ROOT, "deploy", "lab", "container-lab")
sys.path.insert(0, LAB)

import soakdrive  # noqa: E402


class _Proc:
    def __init__(self, rc, out=b""):
        self.returncode = rc
        self.stdout = out


class _FakeCD:
    """Stands in for soakdrive.cd so no docker / postgres is touched."""

    WORKER = "levee-dr-worker"
    WORKER_ID = "node-a"

    def __init__(self, running=b"true", active="active", stuck=""):
        self.running = running
        self.active = active
        self.stuck = stuck
        self.docker_calls = []
        self.sql = []

    def docker(self, args):
        self.docker_calls.append(list(args))
        if args and args[0] == "inspect":
            return _Proc(0, self.running)
        return _Proc(0, b"")

    def psql(self, sql, tolerate=False):
        self.sql.append(sql)
        if sql.startswith("SELECT a.run_id"):
            return self.stuck
        if sql.startswith("SELECT status FROM cluster_nodes"):
            return self.active
        return ""

    def wait_until(self, fn, timeout, what, interval=3.0):
        ok = fn()
        if not ok:
            raise RuntimeError("timeout: %s" % what)
        return ok


class SelfHeal(unittest.TestCase):

    def setUp(self):
        self._orig = soakdrive.cd
        self.addCleanup(setattr, soakdrive, "cd", self._orig)

    def test_worker_left_exited_is_started(self):
        fake = _FakeCD(running=b"false")
        soakdrive.cd = fake
        self.assertTrue(soakdrive.heal_worker())
        self.assertIn(["start", "levee-dr-worker"], fake.docker_calls)

    def test_running_worker_is_not_restarted(self):
        fake = _FakeCD(running=b"true")
        soakdrive.cd = fake
        self.assertTrue(soakdrive.heal_worker())
        self.assertFalse(any(c[0] == "start" for c in fake.docker_calls))

    def test_worker_that_never_registers_reports_false(self):
        fake = _FakeCD(running=b"true", active="offline")
        soakdrive.cd = fake
        self.assertFalse(soakdrive.heal_worker())

    def test_stuck_executing_assignment_is_cleared(self):
        fake = _FakeCD(stuck="run-abc\n")
        soakdrive.cd = fake
        self.assertEqual(1, soakdrive.heal_stuck_assignments())
        updates = [s for s in fake.sql if s.startswith("UPDATE")]
        self.assertEqual(2, len(updates))
        self.assertTrue(any("run_assignment" in s and "run-abc" in s for s in updates))
        self.assertTrue(any(s.startswith("UPDATE runs") and "run-abc" in s for s in updates))

    def test_no_stuck_rows_no_updates(self):
        fake = _FakeCD(stuck="")
        soakdrive.cd = fake
        self.assertEqual(0, soakdrive.heal_stuck_assignments())
        self.assertFalse(any(s.startswith("UPDATE") for s in fake.sql))

    def test_stuck_query_only_targets_executing_plus_approved(self):
        self.assertIn("a.state = 'executing'", soakdrive.STUCK_ASSIGNMENT_SQL)
        self.assertIn("r.status = 'approved'", soakdrive.STUCK_ASSIGNMENT_SQL)


if __name__ == "__main__":
    unittest.main()

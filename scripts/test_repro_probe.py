#!/usr/bin/env python3
"""test_repro_probe.py — 复现探针的结构守卫。

Why: 探针的全部价值在于「复发时能拿到证据」。而证据是靠三件事成立的：
① 探针**重复跑**（一次 run 只能回答「这次红了」）；② 失败时**照样上传产物**
（`if: always()`；只在成功时上传等于永远没有证据）；③ 探针**不洗绿**、也**不
进门禁**（重试会把一次真崩溃洗成一次绿；探针红了不该挡住别人的合并）。

这三件事都只写在 workflow 与脚本的文本里，没有别的机制保证它们不被改掉：
有人把 `if: always()` 删掉、把循环改成跑一次、或者把探针加进主线的 required
checks，门禁都不会报——仓库里还有别的东西会先红，而「证据悄悄没了」正是
这个工作流最该防的失败模式。

所以这里读**入库文本**（workflow YAML + 两个探针脚本），断言它们仍然带着那些
性质。跑法：python -m unittest discover -s scripts -p 'test_*.py'
"""

from __future__ import annotations

import pathlib
import re
import unittest

REPO = pathlib.Path(__file__).resolve().parent.parent
WORKFLOW = REPO / ".github" / "workflows" / "repro-probe.yml"
CALENDAR_PROBE = REPO / "scripts" / "calendar-repro-probe.sh"
BROWSER_PROBE = REPO / "scripts" / "browser-check-probe.sh"
BROWSER_CHECK = REPO / "web" / "scripts" / "browser-check.mjs"
REPRO_DOC = REPO / "docs" / "repro-probes.md"
CI_WORKFLOW = REPO / ".github" / "workflows" / "ci.yml"


class ReproProbeWorkflowTest(unittest.TestCase):
    def setUp(self) -> None:
        self.text = WORKFLOW.read_text(encoding="utf-8")

    def test_the_workflow_exists_and_runs_on_a_schedule(self) -> None:
        self.assertIn("name: Repro Probe", self.text)
        self.assertIn("schedule:", self.text)
        self.assertRegex(self.text, r"cron: '\d+ \d+ \* \* \*'",
                         "the probe must run on a schedule — otherwise it waits for a manual trigger forever")
        self.assertIn("workflow_dispatch:", self.text,
                      "a manual trigger is the escape hatch when someone suspects a recurrence")

    def test_both_probes_are_present(self) -> None:
        self.assertIn("calendar-windows:", self.text)
        self.assertIn("browser-check-windows:", self.text)
        self.assertIn("scripts/calendar-repro-probe.sh", self.text)
        self.assertIn("../scripts/browser-check-probe.sh", self.text)

    def test_both_probes_run_on_windows(self) -> None:
        # 这两条偶发问题都只在 windows-latest 上出现过；探针跑在别的平台上
        # 等于什么都没盯。
        self.assertGreaterEqual(self.text.count("runs-on: windows-latest"), 2)


    def test_job_conditions_work_on_the_scheduled_event(self) -> None:
        """The daily probe must run when the SCHEDULER fires it.

        Why this exists: the original `if: ${{ inputs.calendar != false }}` looked
        right and was right — for workflow_dispatch. The `inputs` CONTEXT is not
        populated for other events, so on the one scheduled run this workflow has
        ever had, BOTH JOBS WERE SKIPPED and nothing recorded that. The roadmap
        meanwhile says "there is a daily probe watching", which was not true.

        Two things are pinned so it cannot happen again:
          1. no job-level condition may reference the bare `inputs` context;
          2. every condition must explicitly permit `schedule`.
        """
        for job_block in re.findall(r"^  [a-z][a-z0-9-]+:\n(?:    .*\n)*", self.text, re.M):
            cond = re.search(r"^    if: (.+)$", job_block, re.M)
            if not cond:
                continue
            # The bare `inputs` CONTEXT, not `github.event.inputs` (the latter is
            # an empty object rather than an unpopulated context, so it is safe).
            bare_inputs = re.search(r"(?<![.\w])inputs\.", cond.group(1))
            self.assertIsNone(
                bare_inputs,
                f"a job condition references the `inputs` context, which is empty on "
                f"schedule events and silently skips the job: {cond.group(1)}")
            self.assertIn(
                "github.event_name", cond.group(1),
                f"the condition must name the event so the scheduled path is explicit: {cond.group(1)}")
            self.assertIn(
                "schedule", cond.group(1),
                f"the condition must explicitly permit the scheduled run: {cond.group(1)}")


    def test_artifacts_are_uploaded_even_when_the_probe_fails(self) -> None:
        uploads = re.findall(
            r"- name: upload repro artifacts\s*\n\s*if: always\(\)", self.text)
        self.assertEqual(len(uploads), 2,
                         "both probes must upload their artifacts with if: always() — "
                         "the failure IS the evidence")

    def test_the_probe_is_not_part_of_the_merge_gate(self) -> None:
        # 主线的 required checks 不含本工作流：探针红了要报出来，但不能挡住
        # 别人的合并（那会把「等复发观察」变成「不许合并」）。
        self.assertNotIn("repro-probe", CI_WORKFLOW.read_text(encoding="utf-8"),
                         "the repro probe must stay OUT of the main CI gate")


class ActionPinsMatchTheMainWorkflowTest(unittest.TestCase):
    """本工作流里的 action 必须与主线 CI 用**同一个** SHA。

    Why: 2026-11-16 实跑探针时两个 job 都在「Set up job」就红了——
    `Unable to resolve action actions/checkout@3d3c42e5aac2ba...`，
    比对后发现手抄 SHA 时少了一个字符（`aac5ba` 抄成 `aac2ba`）。
    actionlint 看不出来：截断后的 SHA 形状仍然是一个 SHA，它只校验格式。
    所以这类错**只有真跑才会暴露**，而真跑一次要等一个 runner。

    这条守卫把「抄错」变成构建时就红：同名的 action，本工作流用的 SHA
    必须逐字出现在 ci.yml 里。它不判断版本新旧（那是 Dependabot / 人工
    的事），只判断「我们到底钉的是不是同一个提交」。
    """

    def setUp(self) -> None:
        self.probe = WORKFLOW.read_text(encoding="utf-8")
        self.ci = CI_WORKFLOW.read_text(encoding="utf-8")

    def test_every_action_pin_names_the_same_commit_as_the_main_workflow(self) -> None:
        used = re.findall(r"uses:\s*(\S+@[0-9a-f]{40})", self.probe)
        self.assertGreaterEqual(len(used), 3,
                                "the probe is expected to pin checkout / setup-go|setup-node / upload-artifact")
        for pin in used:
            name = pin.split("@")[0]
            self.assertIn(pin, self.ci,
                          f"{name} is pinned to a SHA the main CI does not use "
                          f"(hand-copied pins drift by a character and only fail at runtime): {pin}")

    def test_pins_look_like_full_commit_shas(self) -> None:
        # A truncated or short pin resolves to nothing at runtime; the regex in
        # the test above already demands 40 hex chars, so this one asserts the
        # probe did not grow an unpinned `@v3` style reference either.
        for ref in re.findall(r"uses:\s*\S+@(\S+)", self.probe):
            self.assertRegex(ref, r"^[0-9a-f]{40}$",
                             f"an action must be pinned to a full SHA, found {ref!r}")


class ReproProbeScriptsTest(unittest.TestCase):
    def test_calendar_probe_loops_and_records_both_cover_modes(self) -> None:
        text = CALENDAR_PROBE.read_text(encoding="utf-8")
        self.assertIn("for i in $(seq 1 \"$RUNS\")", text,
                      "the probe must repeat — one run cannot answer 'how often'")
        self.assertIn("go test -count=5 -v", text,
                      "the repeated form the台账 asks for")
        self.assertIn("go test -cover -count=5 -v", text,
                      "the -cover form must also run: that is what answers "
                      "'is the crash always tied to the coverage instrumentation'")
        self.assertIn("GOTRACEBACK=all", text,
                      "a crash without a dump is the reason this investigation stalled")

    def test_calendar_probe_does_not_stop_at_the_first_failure(self) -> None:
        text = CALENDAR_PROBE.read_text(encoding="utf-8")
        # 早停会把「十次红一次」与「十次红九次」混成同一件事。
        self.assertNotIn("exit 1\n  fi", text)
        self.assertIn("plain_failures=$((plain_failures + 1))", text)

    def test_calendar_probe_fails_loudly_when_it_reproduces(self) -> None:
        text = CALENDAR_PROBE.read_text(encoding="utf-8")
        self.assertIn("REPRODUCED", text)
        self.assertIn("exit 1", text)

    def test_browser_probe_loops_and_keeps_per_round_evidence(self) -> None:
        text = BROWSER_PROBE.read_text(encoding="utf-8")
        self.assertIn("for i in $(seq 1 \"$RUNS\")", text)
        self.assertIn("BROWSER_CHECK_DUMPIO=1", text,
                      "the browser process's own stdout/stderr is the evidence the "
                      "launch-failure mode was missing")
        self.assertIn("run-${i}.log", text)
        self.assertIn("run-${i}", text)
        self.assertIn("settle_failures", text)
        self.assertIn("launch_failures", text)
        self.assertIn("keyboard_failures", text)

    def test_browser_probe_points_the_frontend_at_the_mock_gateway(self) -> None:
        # 实跑教训（2026-11-16）：漏了这一行，前端会代理到一个不存在的
        # 后端，于是**每个页面都是空的**——探针会以「assert_failures」的样子
        # 指向一个完全错误的排查方向（它不是被探的偶发问题，是探针自己把
        # 环境接错了）。
        text = BROWSER_PROBE.read_text(encoding="utf-8")
        self.assertIn("VITE_API_TARGET", text,
                      "the probe must point the dev server at its own mock gateway")
        self.assertRegex(text, r'export VITE_API_TARGET="http://127\.0\.0\.1:\$\{MOCK_PORT\}"',
                         "VITE_API_TARGET must name the probe's own mock port")

    def test_browser_probe_restarts_the_stateful_mock_gateway_each_round(self) -> None:
        """每一轮都必须拿到一个新的 mock gateway。

        Why: the gateway is stateful. Round 1's 7z flow starts run-1004 and flips
        its in-memory status to running; reusing that process makes round 2 open
        an already-running change, so the StartChange button is absent. The probe
        then reports a failure that is its own state leak, not the flake it is
        meant to observe. The 2026-11-28..12-03 failures were exactly this.
        """
        text = BROWSER_PROBE.read_text(encoding="utf-8")
        self.assertIn("start_mock", text,
                      "each round must start its own mock gateway")
        self.assertIn("stop_mock", text,
                      "the previous gateway must be stopped before the next round")
        self.assertIn("mock-gateway-run-${i}.log", text,
                      "per-round gateway logs are part of the isolation evidence")
        loop = text.split('for i in $(seq 1 "$RUNS"); do', 1)
        self.assertEqual(len(loop), 2, "the browser probe must keep its round loop")
        body = loop[1]
        self.assertLess(body.index("start_mock"), body.index("node scripts/browser-check.mjs"),
                        "the fresh gateway must be up before the browser check runs")
        self.assertNotIn('grep -qs "settle" "$log"', body,
                         "bare 'settle' matches ordinary assertion logs and misclassifies them as mode A")
        self.assertIn('grep -qs "settle timeout after" "$log"', body,
                      "mode A must be identified by the settleDiagnosis line, not any mention of settle")

    def test_browser_probe_classifies_keyboard_mode_separately(self) -> None:
        """模式 C（Enter 未导航）必须单列，不能落进 assert_failures。

        assert_failures 的语义是「已登记偶发之外的新回归」；C 已经实证过一次，
        混进去会让下一次复发被读成新缺陷，也会丢掉它的频率统计。
        """
        text = BROWSER_PROBE.read_text(encoding="utf-8")
        body = text.split('for i in $(seq 1 "$RUNS"); do', 1)[1]
        self.assertIn('grep -qs "FAIL Enter opens the cursor row" "$log"', body,
                      "mode C must match the FAIL line, not the test name (which also appears on pass)")
        self.assertLess(body.index("FAIL Enter opens the cursor row"),
                        body.index("assert_failures=$((assert_failures + 1))"),
                        "mode C must be classified before the generic assert bucket")
        self.assertIn("keyboard_failures=${keyboard_failures}", text,
                      "the summary must report mode C separately")

    def test_browser_check_logs_keyboard_diagnosis_on_enter_failure(self) -> None:
        text = BROWSER_CHECK.read_text(encoding="utf-8")
        self.assertIn("if (!onDetail)", text,
                      "the diagnosis belongs to the failing branch, not to every run")
        self.assertIn("keyboard diagnosis", text)
        for token in ("lv-row-cursor", "activeElement", "el-overlay", "innerText"):
            self.assertIn(token, text,
                          f"keyboard diagnosis must include {token} to distinguish the causes")

    def test_repro_doc_registers_three_modes(self) -> None:
        text = REPRO_DOC.read_text(encoding="utf-8")
        self.assertIn("三个模式", text)
        self.assertIn("keyboard_failures", text)
        self.assertIn("FAIL Enter opens the cursor row", text)
        self.assertIn("keyboard diagnosis", text)

    def test_browser_probe_fails_loudly_when_it_reproduces(self) -> None:
        text = BROWSER_PROBE.read_text(encoding="utf-8")
        self.assertIn("REPRODUCED", text)
        self.assertIn("exit 1", text)


if __name__ == "__main__":
    unittest.main()

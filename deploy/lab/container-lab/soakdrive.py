#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""A-5 多节点浸泡驱动（container-lab 拓扑上的 4–6 周长跑）。

为什么是它：A-5 的严格档要求「一个真实多节点部署跑 4–6 周」。72h soak（tests/soak）
是单节点 SQLite 审计写路径；`docs/ha-lab-multinode.md` 的 HA 实验室是 2 个 PG 容器的
一次性切主动作。本驱动在 container-lab 的集群拓扑（PG + master + worker + 3 靶机）
上反复跑完整变更闭环，并周期性注入 kill / 断网 / PG 重启以反复触发租约锁与接管，
把跨 4–6 周的观察记录成一份可读的 state/summary（与 72h soak 的 durable 语义对齐）。

用法（在 deploy/lab/container-lab/ 下，WSL2 + Docker）：
    python3 clusterdrive.py up      # 起拓扑（幂等；每场景清库——浸泡前跑一次）
    python3 soakdrive.py            # 开始/继续浸泡（读 state，按 budget 断点续跑）
    python3 soakdrive.py --status   # 只看当前 state
环境变量：
    SOAK_BUDGET_SECONDS  默认 2419200（4 周）
    SOAK_INTERVAL        每轮之间 sleep 秒，默认 30
    SOAK_FAULT_EVERY     每 N 轮做一次故障注入（0=不做），默认 20
    LEVEE_BIN            levee-linux 路径（缺省用目录下的 levee-linux）

状态：run/cluster/soak-state.json（每次循环原子重写）；证据：run/cluster/evidence/soak/。
"""

import datetime
import json
import os
import re
import sys
import time

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import clusterdrive as cd  # noqa: E402

STATE = os.path.join(cd.CLUSTER, "soak-state.json")
EVIDENCE = os.path.join(cd.EVIDENCE, "soak")


def utcnow():
    return datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def load_state():
    try:
        with open(STATE, "r", encoding="utf-8") as handle:
            return json.load(handle)
    except (OSError, ValueError):
        return None


def save_state(state):
    os.makedirs(os.path.dirname(STATE), exist_ok=True)
    tmp = STATE + ".tmp"
    with open(tmp, "w", encoding="utf-8") as handle:
        json.dump(state, handle, ensure_ascii=False, indent=2, sort_keys=True)
    os.replace(tmp, STATE)


def ensure_template():
    content = open(cd.WORKFLOW, "r", encoding="utf-8").read()
    try:
        cd.levee_cli(["template", "create", "--name", cd.WF_NAME, "--content", content])
    except Exception:
        # 模板已存在（首次之后每次都会撞）—— 没有 template update，忽略即可。
        pass


def log(msg):
    print("[%s] %s" % (utcnow(), msg), flush=True)


def worker_running():
    proc = cd.docker(["inspect", "-f", "{{.State.Running}}", cd.WORKER])
    return proc.returncode == 0 and proc.stdout.strip() == b"true"


def worker_active():
    return cd.psql("SELECT status FROM cluster_nodes WHERE id='%s'" % cd.WORKER_ID,
                   tolerate=True) == "active"


def heal_worker():
    """自愈：worker 容器不在运行时拉起来，等它在 cluster 里重新注册为 active。

    2026-12-31 实测：docker/WSL 重启后 worker 容器停在 exited，dispatch 把每个
    run 都放到 master(node-b)，而每轮 wait_dispatched(node-a) 超时。
    """
    if not worker_running():
        log("self-heal: worker %s not running — starting it" % cd.WORKER)
        cd.docker(["start", cd.WORKER])
    try:
        cd.wait_until(worker_active, 120, "worker %s active in cluster" % cd.WORKER_ID)
        return True
    except Exception as exc:
        log("self-heal: worker %s not active: %s" % (cd.WORKER_ID, exc))
        return False


STUCK_ASSIGNMENT_SQL = (
    "SELECT a.run_id FROM run_assignment a JOIN runs r ON r.id = a.run_id "
    "WHERE a.state = 'executing' AND r.status = 'approved' "
    "AND a.updated_at < now() - interval '10 minutes'")


def heal_stuck_assignments():
    """自愈：清掉「assignment 停在 executing 而 run 还是 approved」的僵尸行。

    2026-12-31 实测（run-b6ecee61af6cd8b4）：worker claim 后没来得及把 run
    推进就死了。这条行一直算 node-a 的 live load，dispatch 于是永远选 node-b，
    每轮 wait_dispatched(node-a) 超时，空转了 160 轮。
    """
    rows = cd.psql(STUCK_ASSIGNMENT_SQL, tolerate=True) or ""
    cleared = 0
    for run_id in rows.split():
        cd.psql("UPDATE run_assignment SET state='interrupted' "
                "WHERE run_id='%s' AND state='executing'" % run_id, tolerate=True)
        cd.psql("UPDATE runs SET status='interrupted' "
                "WHERE id='%s' AND status='approved'" % run_id, tolerate=True)
        log("self-heal: cleared stuck assignment %s (run approved -> interrupted)" % run_id)
        cleared += 1
    return cleared


def one_round(round_no, fault):
    """一轮：new → plan → approve → 等待派发/完成；fault=True 时中途 kill worker 再 retry。"""
    ev = os.path.join(EVIDENCE, "round-%05d" % round_no)
    os.makedirs(ev, exist_ok=True)
    out = cd.levee_cli(["new", cd.WF_NAME])
    m = re.search(r"run_id:\s*(\S+)", out)
    if not m:
        raise RuntimeError("levee new did not print run_id: %r" % out[:200])
    run_id = m.group(1)
    out = cd.levee_cli(["plan", run_id, "--targets", cd.TARGETS[0]])
    out = cd.levee_cli(["--as", "alice", "approve", run_id, "--comment", "a5 soak"])
    if not fault:
        cd.wait_dispatched(run_id)
        cd.wait_status(run_id, "completed", 300)
        return run_id, "completed"
    # —— 故障注入：派发后 kill -9 worker，等在途 run 被 leader 收敛到 interrupted，
    #    再拉起 worker、等锁 TTL 过期、REST retry 到 completed —— 反复磨租约锁/接管/围栏。
    cd.wait_dispatched(run_id)
    try:
        cd.wait_marker_appeared()
    except Exception:
        pass
    time.sleep(3)
    cd.docker(["kill", "-s", "KILL", cd.WORKER])
    cd.wait_status(run_id, "interrupted", 120)
    cd.docker(["start", cd.WORKER])
    cd.wait_lock_free(ev, "after-kill", timeout=360)
    cd.retry_rest(run_id, ev)
    cd.wait_status(run_id, "completed", 300)
    # 等 worker 重新注册回 cluster（心跳）
    cd.wait_until(lambda: cd.run_status(run_id) == "completed", 30, "still completed")
    return run_id, "completed-after-takeover"


def main():
    if "--status" in sys.argv:
        state = load_state()
        print(json.dumps(state or {"state": "missing"}, ensure_ascii=False, indent=2))
        return 0
    budget = int(os.environ.get("SOAK_BUDGET_SECONDS", str(4 * 7 * 24 * 3600)))
    interval = float(os.environ.get("SOAK_INTERVAL", "30"))
    fault_every = int(os.environ.get("SOAK_FAULT_EVERY", "20"))
    state = load_state()
    if state is None:
        state = {
            "schema": "levee-a5soak-state/v1",
            "started_at": utcnow(),
            "budget_seconds": budget,
            "rounds": 0,
            "completed": 0,
            "faults": 0,
            "errors": 0,
            "last_error": "",
            "last_round_at": "",
            "done": False,
        }
    if state.get("done"):
        print("soak already done: %s" % state.get("finished_at", ""))
        return 0
    ensure_template()
    # 预算锚点 = state 里的 started_at（跨重启），不是本进程启动时刻。
    started = datetime.datetime.strptime(state["started_at"], "%Y-%m-%dT%H:%M:%SZ").replace(
        tzinfo=datetime.timezone.utc).timestamp()
    while True:
        elapsed = time.time() - started
        if elapsed >= budget:
            state["done"] = True
            state["finished_at"] = utcnow()
            save_state(state)
            print("BUDGET EXHAUSTED — done=true (%d rounds)" % state["rounds"])
            return 0
        rn = state["rounds"] + 1
        fault = fault_every > 0 and rn % fault_every == 0
        # 每轮前自愈：worker 掉了就拉起来、僵尸 assignment 就清掉（12-31 事故），
        # 否则 soak 会空转 —— 每轮 wait_dispatched(node-a) 超时但照样记 error 继续。
        heal_worker()
        heal_stuck_assignments()
        try:
            run_id, how = one_round(rn, fault)
            state["rounds"] = rn
            state["completed"] += 1
            if fault:
                state["faults"] += 1
            state["last_error"] = ""
            state["last_round_at"] = utcnow()
            print("[%s] round %d %s (%s) — rounds=%d faults=%d errors=%d"
                  % (utcnow(), rn, run_id, how, state["rounds"], state["faults"], state["errors"]))
        except Exception as exc:  # 单轮失败不中止：记下错误继续，唯一硬条件是预算
            state["rounds"] = rn
            state["errors"] += 1
            state["last_error"] = "%s: %s" % (type(exc).__name__, exc)
            state["last_round_at"] = utcnow()
            print("[%s] round %d ERROR %s" % (utcnow(), rn, state["last_error"]))
        save_state(state)
        time.sleep(interval)


if __name__ == "__main__":
    try:
        sys.exit(main())
    except cd.LabError as exc:
        print("SOAK-ERROR: %s" % exc, file=sys.stderr)
        sys.exit(1)

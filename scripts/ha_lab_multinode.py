#!/usr/bin/env python3
"""Run the opt-in multi-node PostgreSQL HA load/failover lab.

This is LAB-ONLY evidence. It starts two PostgreSQL 16 containers on a
dedicated Docker bridge, each with its own data volume. It configures real
physical streaming replication, loads data with pgbench, runs concurrent
CRUD, disconnects the primary's container network while it keeps running,
promotes the standby, and asks the real pg executor (through SSH) to prove
database-level snapshot restore after failover.

Nothing here is published to the host except loopback SSH ports. The
containers, volumes, network, and ephemeral SSH key are removed afterwards.
"""

from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import secrets
import shutil
import subprocess
import sys
import tempfile
import time

ROOT = Path(__file__).resolve().parents[1]
LAB_IMAGE = "levee-ha-lab-multinode:local"
PG_IMAGE = "postgres:16-alpine"


def _import_write_lab_files():
    try:
        from replay_pg_schema import write_lab_files
    except ImportError:
        sys.path.insert(0, str(Path(__file__).resolve().parent))
        from replay_pg_schema import write_lab_files
    return write_lab_files


class Lab:
    def __init__(self, out_dir: Path, scale: int, duration: int, keep: bool) -> None:
        self.out_dir = out_dir
        self.scale = scale
        self.duration = duration
        self.keep = keep
        self.log_path = out_dir / "commands.log"
        self.run_id = time.strftime("%Y%m%d-%H%M%S") + "-" + secrets.token_hex(2)
        self.primary = f"levee-ha-lab-{self.run_id}-primary"
        self.standby = f"levee-ha-lab-{self.run_id}-standby"
        self.network = f"levee-ha-lab-{self.run_id}-net"
        self.vol_primary = f"levee-ha-lab-{self.run_id}-primary-data"
        self.vol_standby = f"levee-ha-lab-{self.run_id}-standby-data"
        self.created_containers: list[str] = []
        self.created = False
        self.summary: dict[str, object] = {
            "run_id": self.run_id,
            "lab_only": True,
            "scale": scale,
            "duration_seconds": duration,
            "containers": {"primary": self.primary, "standby": self.standby},
            "network": self.network,
            "volumes": {"primary": self.vol_primary, "standby": self.vol_standby},
            "steps": {},
        }

    def log(self, message: str) -> None:
        print(message, flush=True)
        self.out_dir.mkdir(parents=True, exist_ok=True)
        with self.log_path.open("a", encoding="utf-8") as fh:
            fh.write(message + "\n")

    def cmd(
        self,
        args: list[str],
        *,
        check: bool = True,
        cwd: Path | None = None,
        env: dict[str, str] | None = None,
        timeout: int = 600,
        echo: bool = True,
    ) -> subprocess.CompletedProcess[str]:
        start = time.monotonic()
        res = subprocess.run(
            args,
            shell=False,
            cwd=str(cwd) if cwd is not None else None,
            env=env,
            text=True,
            encoding="utf-8",
            errors="replace",
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            timeout=timeout,
        )
        elapsed = time.monotonic() - start
        if echo:
            with self.log_path.open("a", encoding="utf-8") as fh:
                fh.write(f"$ {' '.join(args)}  (exit {res.returncode}, {elapsed:.1f}s)\n")
                if res.stdout.strip():
                    fh.write(res.stdout)
                    if not res.stdout.endswith("\n"):
                        fh.write("\n")
                if res.stderr.strip():
                    fh.write("[stderr]\n" + res.stderr)
                    if not res.stderr.endswith("\n"):
                        fh.write("\n")
        if check and res.returncode != 0:
            raise RuntimeError(
                f"command failed ({res.returncode}): {' '.join(args)}\n"
                f"stdout: {res.stdout[-2000:]}\nstderr: {res.stderr[-2000:]}"
            )
        return res

    def psql(self, container: str, database: str, sql: str, *, echo: bool = False) -> str:
        res = self.cmd(
            [
                "docker", "exec", container, "psql", "-X", "-q", "-t", "-A",
                "-v", "ON_ERROR_STOP=1", "-h", "127.0.0.1", "-p", "5432",
                "-U", "postgres", "-d", database, "-c", sql,
            ],
            echo=echo,
        )
        return res.stdout.strip()

    def wait_psql(self, container: str, database: str, sql: str, predicate, timeout: int = 60) -> str:
        deadline = time.monotonic() + timeout
        last = ""
        while time.monotonic() < deadline:
            res = self.cmd(
                [
                    "docker", "exec", container, "psql", "-X", "-q", "-t", "-A",
                    "-v", "ON_ERROR_STOP=1", "-h", "127.0.0.1", "-p", "5432",
                    "-U", "postgres", "-d", database, "-c", sql,
                ],
                check=False,
                echo=False,
            )
            last = (res.stdout + res.stderr).strip()
            if res.returncode == 0 and predicate(last):
                return last
            time.sleep(0.5)
        raise RuntimeError(f"timed out waiting for {container}: {sql!r}; last={last!r}")

    def wait_pg(self, container: str, timeout: int = 90) -> None:
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            res = self.cmd(
                ["docker", "exec", container, "pg_isready", "-h", "127.0.0.1", "-p", "5432", "-U", "postgres"],
                check=False, echo=False,
            )
            if res.returncode == 0:
                return
            time.sleep(0.5)
        raise RuntimeError(f"PostgreSQL did not become ready in {container}")

    def published_ssh_port(self, container: str) -> int:
        output = self.cmd(["docker", "port", container, "22/tcp"]).stdout.strip()
        for line in output.splitlines():
            host, port = line.rsplit(":", 1)
            if host == "127.0.0.1":
                return int(port)
        raise RuntimeError(f"{container} has no loopback SSH publication: {output!r}")

    def add_known_host(self, known_hosts: Path, port: int) -> None:
        for _ in range(90):
            scan = self.cmd(
                ["ssh-keyscan", "-T", "5", "-p", str(port), "127.0.0.1"],
                check=False, echo=False,
            )
            if scan.returncode == 0 and "ssh-" in scan.stdout:
                with known_hosts.open("a", encoding="utf-8", newline="\n") as fh:
                    fh.write(scan.stdout)
                return
            time.sleep(0.5)
        raise RuntimeError(f"sshd did not become reachable on port {port}")

    def load_baseline(self) -> dict[str, int]:
        raw = self.psql(
            self.primary,
            "levee_ha_load",
            "SELECT json_build_object("
            "'accounts',(SELECT count(*) FROM pgbench_accounts),"
            "'abalance_sum',(SELECT COALESCE(sum(abalance)::bigint,0) FROM pgbench_accounts),"
            "'history',(SELECT count(*) FROM pgbench_history),"
            "'branches',(SELECT count(*) FROM pgbench_branches),"
            "'tellers',(SELECT count(*) FROM pgbench_tellers))::text",
        )
        return json.loads(raw)

    def ensure_tools(self) -> None:
        missing = [
            name for name in ("docker", "go", "ssh-keygen", "ssh-keyscan")
            if shutil.which(name) is None
        ]
        if missing:
            raise RuntimeError("missing required tools: " + ", ".join(missing))

    def cleanup(self) -> None:
        if self.keep:
            self.log(f"keeping containers/network/volumes for inspection (run_id={self.run_id})")
            return
        for container in reversed(self.created_containers):
            self.cmd(["docker", "rm", "-f", container], check=False, echo=False)
        self.cmd(["docker", "network", "rm", self.network], check=False, echo=False)
        self.cmd(["docker", "volume", "rm", self.vol_primary, self.vol_standby], check=False, echo=False)

    def run(self) -> int:
        self.out_dir.mkdir(parents=True, exist_ok=True)
        self.ensure_tools()
        head = self.cmd(["git", "-C", str(ROOT), "rev-parse", "HEAD"], check=False).stdout.strip()
        self.summary["head"] = head
        self.summary["docker_server"] = self.cmd(["docker", "version", "--format", "{{.Server.Version}}"]).stdout.strip()
        self.summary["postgres_image"] = self.cmd(
            ["docker", "image", "inspect", PG_IMAGE, "--format", "{{.Id}}"]
        ).stdout.strip()
        self.log(f"lab run {self.run_id}; repo head {head}; out={self.out_dir}")

        # The existing replay helper builds the SSH-enabled postgres:16-alpine
        # image with an ephemeral authorized key. Reusing it keeps this lab on
        # the same production SSH channel as the other real-server proofs.
        write_lab_files = _import_write_lab_files()
        with tempfile.TemporaryDirectory(prefix="levee-ha-lab-") as tmp:
            tmpdir = Path(tmp)
            ssh_key = tmpdir / "id_ed25519"
            known_hosts = tmpdir / "known_hosts"
            self.cmd(["ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", str(ssh_key)])
            write_lab_files(tmpdir, ssh_key.with_suffix(".pub").read_text(encoding="utf-8"))
            self.log("building ephemeral SSH-enabled PostgreSQL 16 lab image")
            self.cmd(["docker", "build", "--tag", LAB_IMAGE, "."], cwd=tmpdir, timeout=900)

            self.cmd(["docker", "volume", "create", self.vol_primary])
            self.cmd(["docker", "volume", "create", self.vol_standby])
            self.cmd(["docker", "network", "create", "--driver", "bridge", self.network])
            self.created = True

            common = [
                "-e", "POSTGRES_HOST_AUTH_METHOD=trust",
                "-p", "127.0.0.1::22",
            ]
            self.cmd([
                "docker", "run", "-d", "--name", self.primary,
                "--hostname", "pg-primary", "--network", self.network,
                "--network-alias", "pg-primary",
                "--mount", f"type=volume,source={self.vol_primary},target=/var/lib/postgresql/data",
                *common, LAB_IMAGE,
            ])
            self.created_containers.append(self.primary)
            self.wait_pg(self.primary)
            self.summary["steps"]["primary_ready"] = True

            # Configure a real physical replication role and slot. The
            # credentials are trust-only inside the isolated lab network.
            self.psql(self.primary, "postgres", "CREATE ROLE levee_replica REPLICATION LOGIN")
            self.cmd([
                "docker", "exec", "-u", "root", self.primary, "sh", "-c",
                "printf 'host replication all all trust\\n' >> /var/lib/postgresql/data/pg_hba.conf",
            ])
            self.psql(self.primary, "postgres", "SELECT pg_reload_conf()")
            self.psql(self.primary, "postgres", "SELECT pg_create_physical_replication_slot('levee_ha_slot')")

            # Clone into an independent volume, not a directory shared with
            # the primary. pg_basebackup -R writes standby.signal and the
            # primary_conninfo for this container's own network identity.
            clone = self.cmd([
                "docker", "run", "--rm", "--network", self.network,
                "--mount", f"type=volume,source={self.vol_standby},target=/var/lib/postgresql/data",
                "--entrypoint", "sh", PG_IMAGE, "-c",
                "chown -R postgres:postgres /var/lib/postgresql/data && "
                "su-exec postgres pg_basebackup -h pg-primary -p 5432 -U levee_replica "
                "-D /var/lib/postgresql/data -X stream -R -S levee_ha_slot --checkpoint=fast",
            ], timeout=300)
            self.log("standby base backup completed (pg_basebackup exit 0)")

            self.cmd([
                "docker", "run", "-d", "--name", self.standby,
                "--hostname", "pg-standby", "--network", self.network,
                "--network-alias", "pg-standby",
                "--mount", f"type=volume,source={self.vol_standby},target=/var/lib/postgresql/data",
                *common, LAB_IMAGE,
            ])
            self.created_containers.append(self.standby)
            self.wait_pg(self.standby)
            self.wait_psql(self.standby, "postgres", "SELECT pg_is_in_recovery()", lambda v: v == "t")
            self.wait_psql(
                self.primary, "postgres",
                "SELECT count(*) FROM pg_stat_replication WHERE state = 'streaming'",
                lambda v: v == "1",
            )
            self.psql(self.primary, "postgres", "ALTER SYSTEM SET synchronous_standby_names = '*'")
            self.psql(self.primary, "postgres", "SELECT pg_reload_conf()")
            self.wait_psql(
                self.primary, "postgres",
                "SELECT sync_state FROM pg_stat_replication WHERE state = 'streaming'",
                lambda v: v == "sync",
            )
            self.summary["steps"]["streaming_replication"] = "streaming; synchronous_standby_names=*"
            self.summary["postgres_version"] = self.psql(self.primary, "postgres", "SELECT version()")

            # The SSH channels use strict host-key checking and real remote
            # exec inside each node's network namespace.
            primary_ssh_port = self.published_ssh_port(self.primary)
            standby_ssh_port = self.published_ssh_port(self.standby)
            self.add_known_host(known_hosts, primary_ssh_port)
            self.add_known_host(known_hosts, standby_ssh_port)

            # Capture the topology while both nodes are attached, so the
            # report can show independent volumes and a private bridge.
            def docker_json(args: list[str]) -> object:
                return json.loads(self.cmd(args).stdout)

            self.summary["topology_before"] = {
                "primary_mounts": docker_json(["docker", "inspect", "--format", "{{json .Mounts}}", self.primary]),
                "standby_mounts": docker_json(["docker", "inspect", "--format", "{{json .Mounts}}", self.standby]),
                "primary_networks": docker_json(["docker", "inspect", "--format", "{{json .NetworkSettings.Networks}}", self.primary]),
                "standby_networks": docker_json(["docker", "inspect", "--format", "{{json .NetworkSettings.Networks}}", self.standby]),
                "network_inspect": docker_json(["docker", "network", "inspect", self.network]),
            }

            # Large seed + concurrent CRUD through a client container on the
            # same private bridge. Port 5432 is never published to the host.
            self.psql(self.primary, "postgres", "CREATE DATABASE levee_ha_load")
            self.log(f"initializing pgbench scale={self.scale} (about {self.scale * 100000} account rows)")
            self.cmd([
                "docker", "run", "--rm", "--network", self.network,
                "--entrypoint", "pgbench", PG_IMAGE,
                "-i", "-s", str(self.scale), "-h", "pg-primary", "-p", "5432",
                "-U", "postgres", "levee_ha_load",
            ], timeout=600)
            pgbench_args = [
                "docker", "run", "--rm", "--network", self.network,
                "--entrypoint", "pgbench", PG_IMAGE,
                "-c", "12", "-j", "4", "-T", str(self.duration), "-P", "5",
                "-h", "pg-primary", "-p", "5432", "-U", "postgres", "levee_ha_load",
            ]
            self.log("running concurrent pgbench CRUD against primary")
            proc = subprocess.Popen(
                pgbench_args, shell=False, text=True, encoding="utf-8", errors="replace",
                stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
            )
            max_lag = 0
            while proc.poll() is None:
                sample = self.cmd(
                    ["docker", "exec", self.primary, "psql", "-X", "-q", "-t", "-A",
                     "-h", "127.0.0.1", "-p", "5432", "-U", "postgres", "-d", "postgres",
                     "-c", "SELECT COALESCE(MAX(pg_wal_lsn_diff(pg_current_wal_lsn(), replay_lsn)), 0)::bigint "
                           "FROM pg_stat_replication WHERE state = 'streaming'"],
                    check=False, echo=False,
                )
                try:
                    max_lag = max(max_lag, int(sample.stdout.strip()))
                except ValueError:
                    pass
                time.sleep(1)
            pgbench_out = proc.communicate()[0]
            (self.out_dir / "pgbench.out").write_text(pgbench_out, encoding="utf-8")
            if proc.returncode != 0:
                raise RuntimeError(f"pgbench failed ({proc.returncode}): {pgbench_out[-2000:]}")
            self.wait_psql(
                self.primary, "postgres",
                "SELECT count(*) || '|' || COALESCE(MAX(pg_wal_lsn_diff(pg_current_wal_lsn(), replay_lsn)), 0)::bigint "
                "FROM pg_stat_replication WHERE state = 'streaming'",
                lambda v: v.startswith("1|") and int(v.split("|", 1)[1]) <= 0,
                timeout=90,
            )
            baseline = self.load_baseline()
            baseline["max_replay_lag_bytes_during_load"] = max_lag
            self.summary["workload"] = baseline
            self.summary["workload"]["pgbench_tail"] = pgbench_out.strip().splitlines()[-10:]
            self.summary["steps"]["workload"] = "passed; standby replayed through primary WAL at quiesce"
            self.log(f"workload baseline: {baseline}")

            env = os.environ.copy()
            env.update({
                "GOSUMDB": "sum.golang.org",
                "LEVEE_PG_HA_MULTINODE": "1",
                "LEVEE_PG_HA_PRIMARY_PORT": str(primary_ssh_port),
                "LEVEE_PG_HA_STANDBY_PORT": str(standby_ssh_port),
                "LEVEE_PG_HA_KEY": str(ssh_key),
                "LEVEE_PG_HA_KNOWN_HOSTS": str(known_hosts),
                "LEVEE_PG_HA_NETWORK": self.network,
                "LEVEE_PG_HA_PRIMARY_CONTAINER": self.primary,
            })
            self.log("running Go restore proof (network-isolated primary, standby promotion, restore)")
            proof_cmd = [
                "go", "test", "-tags=pgreplay", "./internal/executor/modules/pg",
                "-run", "^TestRealPostgresMultiNodeHARestore$", "-count=1", "-v",
            ]
            try:
                proof = self.cmd(proof_cmd, cwd=ROOT, env=env, timeout=900)
            except Exception:
                proof = None
                raise
            (self.out_dir / "go-test.out").write_text(proof.stdout + proof.stderr, encoding="utf-8")
            if "REAL_PG_HA_MULTINODE_REPLAY PASS" not in proof.stdout:
                raise RuntimeError("Go restore proof passed exit status without the PASS witness")

            # Verify that the heavy CRUD database survived the failover
            # intact. The restore test deliberately drops its own separate
            # database; this one is left live on the promoted standby.
            after = self.wait_psql(
                self.standby, "levee_ha_load",
                "SELECT json_build_object("
                "'accounts',(SELECT count(*) FROM pgbench_accounts),"
                "'abalance_sum',(SELECT COALESCE(sum(abalance)::bigint,0) FROM pgbench_accounts),"
                "'history',(SELECT count(*) FROM pgbench_history),"
                "'branches',(SELECT count(*) FROM pgbench_branches),"
                "'tellers',(SELECT count(*) FROM pgbench_tellers))::text",
                lambda _: True,
            )
            after_obj = json.loads(after)
            after_obj["pg_is_in_recovery"] = self.psql(self.standby, "postgres", "SELECT pg_is_in_recovery()")
            self.summary["workload_after_failover"] = after_obj
            for key in ("accounts", "abalance_sum", "history", "branches", "tellers"):
                if baseline[key] != after_obj[key]:
                    raise RuntimeError(f"CRUD data changed across failover for {key}: {baseline[key]} != {after_obj[key]}")
            if after_obj["pg_is_in_recovery"] != "f":
                raise RuntimeError("standby was not promoted")
            primary_running = self.cmd(
                ["docker", "inspect", "--format", "{{.State.Running}}", self.primary]
            ).stdout.strip()
            primary_networks = json.loads(self.cmd(
                ["docker", "inspect", "--format", "{{json .NetworkSettings.Networks}}", self.primary]
            ).stdout)
            network_containers = json.loads(self.cmd(
                ["docker", "network", "inspect", "--format", "{{json .Containers}}", self.network]
            ).stdout)
            self.summary["topology_after"] = {
                "old_primary_state_running": primary_running,
                "old_primary_networks": primary_networks,
                "lab_network_containers": network_containers,
            }
            if primary_running != "true" or self.network in primary_networks:
                raise RuntimeError("old primary was not both running and network-isolated")
            if self.primary in self.cmd(
                ["docker", "network", "inspect", "--format", "{{range .Containers}}{{.Name}} {{end}}", self.network]
            ).stdout.split():
                raise RuntimeError("old primary is still attached to the lab network")
            self.summary["steps"]["failover_and_restore"] = "passed"
            self.summary["steps"]["crud_data_survived"] = "exact equality on accounts, abalance sum, history, branches, tellers"
            self.summary["result"] = "PASS"
            self.log("HA_LAB_MULTINODE PASS")
            return 0

    def write_summary(self, error: str | None = None) -> None:
        if error:
            self.summary["result"] = "FAIL"
            self.summary["error"] = error
        (self.out_dir / "summary.json").write_text(
            json.dumps(self.summary, ensure_ascii=False, indent=2) + "\n", encoding="utf-8"
        )


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out-dir", type=Path, default=None)
    parser.add_argument("--scale", type=int, default=5, help="pgbench scale; 1 ≈ 100k account rows")
    parser.add_argument("--duration", type=int, default=20, help="pgbench concurrent CRUD seconds")
    parser.add_argument("--keep", action="store_true", help="keep containers/volumes/network for debugging")
    args = parser.parse_args()
    if args.scale < 1 or args.duration < 1:
        parser.error("--scale and --duration must be positive")
    out = args.out_dir or Path.cwd() / "ha-lab-runs" / (time.strftime("%Y%m%d-%H%M%S"))
    lab = Lab(out, args.scale, args.duration, args.keep)
    error = None
    try:
        return lab.run()
    except Exception as exc:  # write evidence before cleanup
        error = str(exc)
        lab.log("LAB FAILED: " + error)
        raise
    finally:
        try:
            lab.write_summary(error)
        finally:
            lab.cleanup()


if __name__ == "__main__":
    sys.exit(main())

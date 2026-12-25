#!/usr/bin/env python3
"""Run the MySQL GTID replica-repoint proof on three isolated containers.

Only the target replica's SSH port is published on loopback. No MySQL port is
published. Replication and administrative passwords are generated at runtime,
and every container, the private network, and ephemeral SSH keys are removed.
"""

from __future__ import annotations

import os
from pathlib import Path
import secrets
import shutil
import subprocess
import sys
import tempfile
import time
from collections.abc import Callable

CONTAINERS = {
    "db01": "levee-mysql-replica-a",
    "db02": "levee-mysql-replica-b",
    "db03": "levee-mysql-replica-c",
}
NETWORK = "levee-mysql-replica-net"
IMAGE = "levee-mysql-replica:local"
ROOT = Path(__file__).resolve().parents[1]


def run(args: list[str], **kwargs: object) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        args,
        shell=False,
        check=True,
        text=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        **kwargs,
    )


def require_tools() -> None:
    missing = [name for name in ("docker", "go", "ssh-keygen", "ssh-keyscan") if shutil.which(name) is None]
    if missing:
        raise RuntimeError("missing required tools: " + ", ".join(missing))


def write_lab_files(directory: Path, public_key: str) -> None:
    directory.joinpath("authorized_keys").write_text(public_key, encoding="utf-8", newline="\n")
    directory.joinpath("replay-start").write_text(
        "#!/bin/sh\nset -eu\n/usr/local/bin/docker-entrypoint.sh mysqld \"$@\" &\nexec /usr/sbin/sshd -D -e\n",
        encoding="utf-8",
        newline="\n",
    )
    directory.joinpath("replay-start").chmod(0o755)
    directory.joinpath("Dockerfile").write_text(
        """FROM mysql:8.0
RUN microdnf install -y openssh-server \
    && microdnf clean all \
    && mkdir -p /run/sshd /root/.ssh \
    && ssh-keygen -A \
    && sed -i 's/^#\\?PasswordAuthentication.*/PasswordAuthentication no/' /etc/ssh/sshd_config \
    && sed -i 's/^#\\?PermitRootLogin.*/PermitRootLogin prohibit-password/' /etc/ssh/sshd_config \
    && usermod -U root
COPY authorized_keys /root/.ssh/authorized_keys
COPY replay-start /usr/local/bin/replay-start
RUN chown -R root:root /root/.ssh \
    && chmod 700 /root/.ssh \
    && chmod 600 /root/.ssh/authorized_keys \
    && chmod 755 /usr/local/bin/replay-start
EXPOSE 22
ENTRYPOINT ["/usr/local/bin/replay-start"]
""",
        encoding="utf-8",
        newline="\n",
    )


def mysql(node: str, sql: str) -> str:
    return run(["docker", "exec", "-i", CONTAINERS[node], "mysql", "--no-defaults", "-N", "-B", "-uroot"], input=sql).stdout.strip()


def mysql_status(node: str) -> str:
    return run(
        ["docker", "exec", "-i", CONTAINERS[node], "mysql", "--no-defaults", "-B", "--column-names", "-uroot"],
        input="SHOW SLAVE STATUS\\G",
    ).stdout.strip()


def wait_for(description: str, probe: Callable[[], bool], attempts: int = 90) -> None:
    for _ in range(attempts):
        if probe():
            return
        time.sleep(1)
    raise RuntimeError("timed out waiting for " + description)


def wait_for_mysql(node: str) -> None:
    def ready() -> bool:
        probe = subprocess.run(
            ["docker", "exec", CONTAINERS[node], "mysqladmin", "ping", "-h", "127.0.0.1", "-uroot", "--silent"],
            shell=False,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        return probe.returncode == 0

    wait_for("MySQL on " + node, ready)


def published_ssh_port() -> int:
    output = run(["docker", "port", CONTAINERS["db03"], "22/tcp"]).stdout.strip()
    for line in output.splitlines():
        host, port = line.rsplit(":", 1)
        if host == "127.0.0.1":
            return int(port)
    raise RuntimeError("target container has no loopback SSH publication: " + output)


def write_known_hosts(destination: Path, port: int) -> None:
    def scanned() -> bool:
        scan = subprocess.run(
            ["ssh-keyscan", "-T", "5", "-p", str(port), "127.0.0.1"],
            shell=False,
            text=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
        )
        if scan.returncode == 0 and "ssh-" in scan.stdout:
            destination.write_text(scan.stdout, encoding="utf-8", newline="\n")
            return True
        return False

    wait_for("sshd and strict known_hosts capture", scanned, attempts=60)


def prepare_topology() -> None:
    for node in CONTAINERS:
        wait_for_mysql(node)
    admin_password = secrets.token_urlsafe(24)
    replication_password = secrets.token_urlsafe(24)
    # Create accounts only on the old primary and let them replicate. Creating
    # them independently would leave a different local GTID on each node; the
    # switch correctly refuses that divergent topology.
    mysql("db01", f"""
CREATE USER IF NOT EXISTS 'levee'@'%' IDENTIFIED BY '{admin_password}';
GRANT ALL PRIVILEGES ON *.* TO 'levee'@'%';
CREATE USER IF NOT EXISTS 'repl'@'%' IDENTIFIED BY '{replication_password}';
GRANT REPLICATION SLAVE ON *.* TO 'repl'@'%';
""")
    run(
        ["docker", "exec", "-i", CONTAINERS["db03"], "sh", "-c", "umask 077; cat > /root/.my.cnf"],
        input="[client]\nuser=levee\npassword=" + admin_password + "\nssl-mode=REQUIRED\n",
    )
    for node in ("db02", "db03"):
        # Only these fresh tmpfs containers may be reset. Independent MySQL
        # initialization leaves local GTIDs; a real switch must refuse them
        # rather than silently discarding that divergence.
        mysql(node, f"""
STOP SLAVE;
RESET MASTER;
CHANGE MASTER TO MASTER_HOST='db01', MASTER_USER='repl', MASTER_PASSWORD='{replication_password}', MASTER_AUTO_POSITION=1, MASTER_SSL=1, MASTER_SSL_VERIFY_SERVER_CERT=0;
START SLAVE;
SET GLOBAL read_only=ON;
SET GLOBAL super_read_only=ON;
""")
        try:
            wait_for(
                "healthy initial replication on " + node,
                lambda node=node: "IO_Running: Yes" in mysql_status(node)
                and "SQL_Running: Yes" in mysql_status(node),
            )
        except RuntimeError:
            sys.stderr.write("\nFinal replication status on " + node + ":\n" + mysql_status(node) + "\n")
            raise
    mysql("db01", """
CREATE DATABASE levee_test;
CREATE TABLE levee_test.events (id INT PRIMARY KEY, source VARCHAR(64) NOT NULL);
INSERT INTO levee_test.events VALUES (1, 'old-primary');
""")
    def row_count(node: str) -> str:
        # Tolerate the transient `Unknown database 'levee_test'` (mysql exits 1)
        # that a fresh replica returns until CREATE DATABASE replicates: a
        # single failed probe must retry, not abort the whole drill.
        probe = subprocess.run(
            ["docker", "exec", "-i", CONTAINERS[node], "mysql", "--no-defaults", "-N", "-B", "-uroot"],
            shell=False, text=True, input="SELECT count(*) FROM levee_test.events",
            stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        )
        return probe.stdout.strip() if probe.returncode == 0 else ""

    for node in ("db02", "db03"):
        wait_for("initial row on " + node, lambda node=node: row_count(node) == "1")

    # Build a real relay backlog on the target. The candidate has the row, while
    # the target has retrieved but deliberately not applied it.
    mysql("db03", "STOP SLAVE SQL_THREAD")
    mysql("db01", "INSERT INTO levee_test.events VALUES (2, 'relay-backlog')")
    wait_for("candidate relay coverage", lambda: row_count("db02") == "2")
    drained = """SELECT GTID_SUBSET(
  (SELECT RECEIVED_TRANSACTION_SET FROM performance_schema.replication_connection_status WHERE CHANNEL_NAME = ''),
  @@GLOBAL.gtid_executed)"""
    wait_for("retrieved-but-unapplied target relay backlog", lambda: mysql("db03", drained) == "0")


def main() -> int:
    require_tools()
    for name in CONTAINERS.values():
        if subprocess.run(["docker", "inspect", name], shell=False, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0:
            raise RuntimeError(name + " already exists; refusing to replace it")
    if subprocess.run(["docker", "network", "inspect", NETWORK], shell=False, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0:
        raise RuntimeError(NETWORK + " already exists; refusing to replace it")

    created: list[str] = []
    network_created = False
    proof_succeeded = False
    with tempfile.TemporaryDirectory(prefix="levee-mysql-replica-") as raw_dir:
        lab = Path(raw_dir)
        key = lab / "id_ed25519"
        known_hosts = lab / "known_hosts"
        run(["ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", str(key)])
        write_lab_files(lab, key.with_suffix(".pub").read_text(encoding="utf-8"))
        try:
            run(["docker", "build", "--tag", IMAGE, "."], cwd=lab)
            run(["docker", "network", "create", "--driver", "bridge", NETWORK])
            network_created = True
            for server_id, node in enumerate(CONTAINERS, start=1):
                command = [
                    "docker", "run", "-d", "--name", CONTAINERS[node],
                    "--network", NETWORK, "--network-alias", node,
                    "--tmpfs", "/var/lib/mysql", "--env", "MYSQL_ALLOW_EMPTY_PASSWORD=1",
                ]
                if node == "db03":
                    command += ["--publish", "127.0.0.1::22"]
                command += [
                    IMAGE,
                    f"--server-id={server_id}", "--gtid-mode=ON", "--enforce-gtid-consistency=ON",
                    "--log-bin=mysql-bin", "--log-slave-updates=ON", "--binlog-format=ROW", "--skip-name-resolve",
                ]
                run(command)
                created.append(CONTAINERS[node])
            prepare_topology()
            port = published_ssh_port()
            write_known_hosts(known_hosts, port)
            env = os.environ.copy()
            env.update({
                "GOSUMDB": "sum.golang.org",
                "LEVEE_MYSQL_REPLICA_REPLAY": "1",
                "LEVEE_MYSQL_REPLAY_PORT": str(port),
                "LEVEE_MYSQL_REPLAY_KEY": str(key),
                "LEVEE_MYSQL_REPLAY_KNOWN_HOSTS": str(known_hosts),
            })
            proof = run([
                "go", "test", "-tags=mysqlreplay", "./internal/executor/modules/mysql",
                "-run", "^TestRealMySQLReplicaSwitchReplay$", "-count=1", "-v",
            ], cwd=ROOT, env=env)
            sys.stdout.write(proof.stdout)
            proof_succeeded = True
        finally:
            if not proof_succeeded:
                for name in created:
                    logs = subprocess.run(
                        ["docker", "logs", "--tail", "80", name], shell=False, text=True,
                        stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                    )
                    sys.stderr.write("\n--- " + name + " ---\n" + logs.stdout)
            for name in reversed(created):
                subprocess.run(["docker", "rm", "-f", name], shell=False, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            if network_created:
                subprocess.run(["docker", "network", "rm", NETWORK], shell=False, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    print("MYSQL_REPLICA_REPLAY launcher: PASS (containers, private network, credentials, and ephemeral keys removed)")
    return 0


if __name__ == "__main__":
    try:
        raise SystemExit(main())
    except (RuntimeError, subprocess.CalledProcessError) as exc:
        if isinstance(exc, subprocess.CalledProcessError) and exc.stdout:
            print(exc.stdout, file=sys.stderr)
        print(f"MYSQL_REPLICA_REPLAY launcher: FAIL: {exc}", file=sys.stderr)
        raise SystemExit(1) from exc

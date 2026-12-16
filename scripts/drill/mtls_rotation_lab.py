#!/usr/bin/env python3
"""Live mTLS rotation lab for levee serve.

Builds real CA material with OpenSSL (a server root plus two independent client
CAs), starts a real `levee serve` with client-certificate verification, and
proves the #602/#605 hot-reload paths on a live listener:

1. initial: old client cert accepted, new client cert rejected;
2. overlap: --http-client-ca contains old+new, both accepted;
3. converge: only the new CA remains, old rejected / new accepted;
4. server leaf rotation: atomically replace --tls-cert/--tls-key and observe a
   new serial on the next handshake without restarting levee.

No production CA or credentials are used. Private keys stay in the work dir and
are never written to the evidence artifact.
"""
from __future__ import annotations

import argparse
import datetime as dt
import http.client
import json
import os
from pathlib import Path
import socket
import ssl
import subprocess
import sys
import time
import traceback


def openssl(work: Path, *args: str) -> subprocess.CompletedProcess[str]:
    # The executable is a fixed literal; only OpenSSL's own arguments vary.
    proc = subprocess.run(["openssl", *args], cwd=work, text=True, capture_output=True, check=False)
    if proc.returncode != 0:
        raise RuntimeError(
            f"openssl failed ({proc.returncode}): {' '.join(args)}\n"
            f"stdout: {proc.stdout[-2000:]}\nstderr: {proc.stderr[-2000:]}"
        )
    return proc


def write(path: Path, text: str) -> None:
    path.write_text(text, encoding="utf-8")


def free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind(("127.0.0.1", 0))
        return int(sock.getsockname()[1])


def make_root(work: Path) -> tuple[Path, Path]:
    key = work / "root.key"
    cert = work / "root.pem"
    openssl(work, "req", "-x509", "-newkey", "rsa:2048", "-nodes",
            "-keyout", str(key), "-out", str(cert), "-days", "2",
            "-subj", "/CN=levee-rotation-lab-root",
            "-addext", "basicConstraints=critical,CA:TRUE",
            "-addext", "keyUsage=critical,keyCertSign,cRLSign")
    return cert, key


def make_ca(work: Path, name: str) -> tuple[Path, Path]:
    key = work / f"{name}.key"
    cert = work / f"{name}.pem"
    openssl(work, "req", "-x509", "-newkey", "rsa:2048", "-nodes",
            "-keyout", str(key), "-out", str(cert), "-days", "2",
            "-subj", f"/CN=levee-rotation-lab-{name}",
            "-addext", "basicConstraints=critical,CA:TRUE",
            "-addext", "keyUsage=critical,keyCertSign,cRLSign")
    return cert, key


def make_leaf(
    work: Path,
    name: str,
    issuer_cert: Path,
    issuer_key: Path,
    *,
    server: bool,
) -> tuple[Path, Path]:
    key = work / f"{name}.key"
    csr = work / f"{name}.csr"
    cert = work / f"{name}.pem"
    openssl(work, "req", "-new", "-newkey", "rsa:2048", "-nodes",
            "-keyout", str(key), "-out", str(csr),
            "-subj", f"/CN=levee-rotation-lab-{name}")
    ext = work / f"{name}.ext"
    if server:
        write(ext, "\n".join([
            "basicConstraints=critical,CA:FALSE",
            "keyUsage=critical,digitalSignature,keyEncipherment",
            "extendedKeyUsage=serverAuth",
            "subjectAltName=IP:127.0.0.1",
        ]) + "\n")
    else:
        write(ext, "\n".join([
            "basicConstraints=critical,CA:FALSE",
            "keyUsage=critical,digitalSignature",
            "extendedKeyUsage=clientAuth",
        ]) + "\n")
    openssl(work, "x509", "-req", "-in", str(csr),
            "-CA", str(issuer_cert), "-CAkey", str(issuer_key), "-CAcreateserial",
            "-out", str(cert), "-days", "2", "-extfile", str(ext))
    return cert, key


def client_context(root: Path, cert: Path, key: Path) -> ssl.SSLContext:
    ctx = ssl.create_default_context(cafile=str(root))
    ctx.minimum_version = ssl.TLSVersion.TLSv1_2
    ctx.load_cert_chain(certfile=str(cert), keyfile=str(key))
    return ctx


def handshake(port: int, ctx: ssl.SSLContext) -> str:
    with socket.create_connection(("127.0.0.1", port), timeout=5) as raw:
        with ctx.wrap_socket(raw, server_hostname="127.0.0.1") as tls:
            cert = tls.getpeercert()
            if not cert:
                raise RuntimeError("server presented no certificate")
            return str(cert.get("serialNumber", ""))


def health(port: int, ctx: ssl.SSLContext) -> int:
    conn = http.client.HTTPSConnection("127.0.0.1", port, context=ctx, timeout=5)
    try:
        conn.request("GET", "/healthz")
        resp = conn.getresponse()
        resp.read()
        return int(resp.status)
    finally:
        conn.close()


def wait_handshake(port: int, ctx: ssl.SSLContext, timeout: float = 30) -> str:
    deadline = time.monotonic() + timeout
    last: Exception | None = None
    while time.monotonic() < deadline:
        try:
            return handshake(port, ctx)
        except Exception as exc:  # noqa: BLE001 - diagnostic path
            last = exc
            time.sleep(0.3)
    raise TimeoutError(f"handshake never succeeded: {last}")


def wait_health(port: int, ctx: ssl.SSLContext, timeout: float = 30) -> None:
    deadline = time.monotonic() + timeout
    last: Exception | None = None
    while time.monotonic() < deadline:
        try:
            if health(port, ctx) == 200:
                return
        except Exception as exc:  # noqa: BLE001 - server may still reject the cert
            last = exc
        time.sleep(0.3)
    raise TimeoutError(f"mTLS health never succeeded: {last}")


def wait_rejected(port: int, ctx: ssl.SSLContext, timeout: float = 30) -> None:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            if health(port, ctx) == 200:
                time.sleep(0.3)
                continue
        except (ssl.SSLError, ConnectionError, OSError):
            return
    raise AssertionError("untrusted client certificate was accepted")


def wait_serial(port: int, ctx: ssl.SSLContext, want: str, timeout: float = 30) -> str:
    deadline = time.monotonic() + timeout
    last = ""
    while time.monotonic() < deadline:
        try:
            last = handshake(port, ctx)
            if last == want:
                return last
        except Exception:  # noqa: BLE001 - listener may still serve the old leaf
            pass
        time.sleep(0.3)
    raise TimeoutError(f"serial did not become {want}, last={last}")


def stop(proc: subprocess.Popen | None) -> None:
    if proc is None:
        return
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=15)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=5)


def run_lab(work: Path, levee_bin: Path) -> None:
    work.mkdir(parents=True, exist_ok=True)
    evidence = work / "evidence"
    evidence.mkdir(parents=True, exist_ok=True)

    root, root_key = make_root(work)
    old_ca, old_ca_key = make_ca(work, "client-ca-old")
    new_ca, new_ca_key = make_ca(work, "client-ca-new")
    server_a, server_a_key = make_leaf(work, "server-a", root, root_key, server=True)
    server_b, server_b_key = make_leaf(work, "server-b", root, root_key, server=True)
    client_old, client_old_key = make_leaf(work, "client-old", old_ca, old_ca_key, server=False)
    client_new, client_new_key = make_leaf(work, "client-new", new_ca, new_ca_key, server=False)

    ca_bundle = work / "client-ca-bundle.pem"
    ca_bundle.write_bytes(old_ca.read_bytes())

    config = work / "levee-config.yaml"
    write(config, "\n".join([
        "server:",
        f"  data_dir: {work.as_posix()}/data",
        "  log_level: info",
        "database:",
        "  driver: sqlite",
        f"  path: {work.as_posix()}/levee.db",
        "",
    ]))

    http_port = free_port()
    grpc_port = free_port()
    log = (work / "levee.log").open("wb")
    levee = subprocess.Popen(
        [
            str(levee_bin), "-c", str(config), "serve",
            "--addr", f"127.0.0.1:{grpc_port}",
            "--http-addr", f"127.0.0.1:{http_port}",
            "--tls-cert", str(server_a), "--tls-key", str(server_a_key),
            "--http-client-ca", str(ca_bundle),
            "--tls-reload-interval", "1s",
            "--insecure",
        ],
        cwd=work, stdout=log, stderr=subprocess.STDOUT,
    )
    started = dt.datetime.now(dt.UTC).isoformat()
    try:
        old_ctx = client_context(root, client_old, client_old_key)
        new_ctx = client_context(root, client_new, client_new_key)

        old_serial = wait_handshake(http_port, old_ctx)
        if health(http_port, old_ctx) != 200:
            raise AssertionError("health endpoint did not return 200 over mTLS")

        rejected = False
        try:
            if health(http_port, new_ctx) != 200:
                rejected = True
        except (ssl.SSLError, ConnectionError, OSError):
            rejected = True
        if not rejected:
            raise AssertionError("new client cert was accepted before its CA was trusted")

        ca_bundle.write_bytes(old_ca.read_bytes() + new_ca.read_bytes())
        wait_health(http_port, new_ctx, timeout=15)
        if health(http_port, new_ctx) != 200:
            raise AssertionError("new client cert failed during overlap window")
        if health(http_port, old_ctx) != 200:
            raise AssertionError("old client cert failed during overlap window")

        ca_bundle.write_bytes(new_ca.read_bytes())
        wait_rejected(http_port, old_ctx, timeout=15)
        wait_health(http_port, new_ctx, timeout=15)

        server_b_cert = server_b.read_bytes()
        server_b_key_bytes = server_b_key.read_bytes()
        tmp_cert = server_a.with_suffix(".pem.tmp")
        tmp_key = server_a_key.with_suffix(".key.tmp")
        tmp_cert.write_bytes(server_b_cert)
        tmp_key.write_bytes(server_b_key_bytes)
        os.replace(tmp_cert, server_a)
        os.replace(tmp_key, server_a_key)
        expected_serial = openssl(
            work, "x509", "-in", str(server_b), "-noout", "-serial",
        ).stdout.strip().split("=", 1)[1]
        after_serial = wait_serial(http_port, new_ctx, expected_serial, timeout=15)
        if health(http_port, new_ctx) != 200:
            raise AssertionError("health failed after server certificate rotation")

        receipt = {
            "scenario": "live_mtls_rotation",
            "result": "passed",
            "started_at": started,
            "finished_at": dt.datetime.now(dt.UTC).isoformat(),
            "phases": [
                {"phase": "initial_old_ca", "old_client": "accepted", "new_client": "rejected"},
                {"phase": "overlap_old_plus_new_ca", "old_client": "accepted", "new_client": "accepted"},
                {"phase": "new_ca_only", "old_client": "rejected", "new_client": "accepted"},
                {
                    "phase": "server_leaf_rotated",
                    "serial_before": old_serial,
                    "serial_after": after_serial,
                    "health": "200",
                },
            ],
        }
        (evidence / "mtls-rotation-live.json").write_text(
            json.dumps(receipt, indent=2), encoding="utf-8"
        )
        print(json.dumps(receipt, indent=2))
    except Exception:
        log.close()
        if (work / "levee.log").exists():
            print("--- levee log tail ---", file=sys.stderr)
            print((work / "levee.log").read_text(errors="replace")[-4000:], file=sys.stderr)
        raise
    finally:
        stop(levee)
        if not log.closed:
            log.close()


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--work-dir", required=True, type=Path)
    parser.add_argument("--levee-bin", required=True, type=Path)
    args = parser.parse_args()
    try:
        run_lab(args.work_dir.resolve(), args.levee_bin.resolve())
        return 0
    except Exception as exc:  # noqa: BLE001 - CLI boundary
        traceback.print_exc()
        print(f"mTLS rotation lab failed: {exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())

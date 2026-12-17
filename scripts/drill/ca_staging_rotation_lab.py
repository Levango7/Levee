#!/usr/bin/env python3
"""Staging-style two-tier CA rotation lab for levee serve.

The existing mtls_rotation_lab.py uses independent self-signed client CAs. This
lab covers the production-shaped case: an offline root CA signs an intermediate
CA, and the intermediate signs both the LEVEE server leaf and the OpsMesh client
leaf. The server presents leaf+intermediate, the client presents leaf+
intermediate, and LEVEE trusts only the root.

It then exercises two rotations on a live listener:

1. intermediate rotation under the same root: a client issued by intermediate B
   is accepted without changing --http-client-ca; the server leaf is switched to
   the B chain and the next handshake presents the new serial;
2. root rotation: root B + intermediate C are introduced, the CA bundle moves
   through root A -> A+B -> B, and the server leaf moves to the C chain. The old
   client is rejected only after the overlap window closes.

No production or public CA is used. Private keys stay in the work directory and
never enter the evidence artifact.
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


def make_root(work: Path, name: str) -> tuple[Path, Path]:
    key = work / f"{name}.key"
    cert = work / f"{name}.pem"
    openssl(work, "req", "-x509", "-newkey", "rsa:2048", "-nodes",
            "-keyout", str(key), "-out", str(cert), "-days", "2",
            "-subj", f"/CN=levee-staging-{name}",
            "-addext", "basicConstraints=critical,CA:TRUE",
            "-addext", "keyUsage=critical,keyCertSign,cRLSign",
            "-addext", "subjectKeyIdentifier=hash")
    return cert, key


def make_intermediate(
    work: Path,
    name: str,
    root_cert: Path,
    root_key: Path,
) -> tuple[Path, Path]:
    key = work / f"{name}.key"
    csr = work / f"{name}.csr"
    cert = work / f"{name}.pem"
    ext = work / f"{name}.ext"
    openssl(work, "req", "-new", "-newkey", "rsa:2048", "-nodes",
            "-keyout", str(key), "-out", str(csr),
            "-subj", f"/CN=levee-staging-{name}")
    write(ext, "\n".join([
        "basicConstraints=critical,CA:TRUE,pathlen:0",
        "keyUsage=critical,keyCertSign,cRLSign",
        "subjectKeyIdentifier=hash",
        "authorityKeyIdentifier=keyid,issuer",
    ]) + "\n")
    openssl(work, "x509", "-req", "-in", str(csr),
            "-CA", str(root_cert), "-CAkey", str(root_key), "-CAcreateserial",
            "-out", str(cert), "-days", "2", "-extfile", str(ext))
    return cert, key


def make_leaf(
    work: Path,
    name: str,
    issuer_cert: Path,
    issuer_key: Path,
    *,
    server: bool,
    uri_san: str = "",
) -> tuple[Path, Path]:
    key = work / f"{name}.key"
    csr = work / f"{name}.csr"
    cert = work / f"{name}.pem"
    openssl(work, "req", "-new", "-newkey", "rsa:2048", "-nodes",
            "-keyout", str(key), "-out", str(csr),
            "-subj", f"/CN=levee-staging-{name}")
    ext = work / f"{name}.ext"
    lines = [
        "basicConstraints=critical,CA:FALSE",
        "subjectKeyIdentifier=hash",
        "authorityKeyIdentifier=keyid,issuer",
    ]
    if server:
        lines += [
            "keyUsage=critical,digitalSignature,keyEncipherment",
            "extendedKeyUsage=serverAuth",
            "subjectAltName=IP:127.0.0.1",
        ]
    else:
        lines += [
            "keyUsage=critical,digitalSignature",
            "extendedKeyUsage=clientAuth",
        ]
        if uri_san:
            lines.append(f"subjectAltName=URI:{uri_san}")
    write(ext, "\n".join(lines) + "\n")
    openssl(work, "x509", "-req", "-in", str(csr),
            "-CA", str(issuer_cert), "-CAkey", str(issuer_key), "-CAcreateserial",
            "-out", str(cert), "-days", "2", "-extfile", str(ext))
    return cert, key


def chain_file(work: Path, name: str, leaf: Path, issuer: Path) -> Path:
    path = work / f"{name}-chain.pem"
    path.write_bytes(leaf.read_bytes() + issuer.read_bytes())
    return path


def client_context(ca: Path, cert_chain: Path, key: Path) -> ssl.SSLContext:
    ctx = ssl.create_default_context(cafile=str(ca))
    ctx.minimum_version = ssl.TLSVersion.TLSv1_2
    ctx.load_cert_chain(certfile=str(cert_chain), keyfile=str(key))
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
        except Exception:  # noqa: BLE001 - listener may still serve the old chain
            pass
        time.sleep(0.3)
    raise TimeoutError(f"serial did not become {want}, last={last}")


def serial(path: Path) -> str:
    return openssl(path.parent, "x509", "-in", str(path), "-noout", "-serial").stdout.strip().split("=", 1)[1]


def rotate(work: Path, src_cert: Path, dst_cert: Path, src_key: Path, dst_key: Path) -> None:
    # Replace the pair through temp files so a concurrent reload either sees the
    # old pair or the new pair, never a half-written PEM.
    tmp_cert = work / (dst_cert.name + ".tmp")
    tmp_key = work / (dst_key.name + ".tmp")
    tmp_cert.write_bytes(src_cert.read_bytes())
    tmp_key.write_bytes(src_key.read_bytes())
    os.replace(tmp_cert, dst_cert)
    os.replace(tmp_key, dst_key)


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

    root_a, root_a_key = make_root(work, "root-a")
    intermediate_a, intermediate_a_key = make_intermediate(
        work, "intermediate-a", root_a, root_a_key,
    )
    server_a, server_a_key = make_leaf(
        work, "server-a", intermediate_a, intermediate_a_key, server=True,
    )
    client_a, client_a_key = make_leaf(
        work, "client-a", intermediate_a, intermediate_a_key, server=False,
        uri_san="spiffe://levee/tenant/default/service/opsmesh",
    )
    server_a_chain = chain_file(work, "server-a", server_a, intermediate_a)
    client_a_chain = chain_file(work, "client-a", client_a, intermediate_a)

    ca_bundle = work / "client-ca-bundle.pem"
    ca_bundle.write_bytes(root_a.read_bytes())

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
            "--tls-cert", str(server_a_chain), "--tls-key", str(server_a_key),
            "--http-client-ca", str(ca_bundle),
            "--tls-reload-interval", "1s",
            "--insecure",
        ],
        cwd=work, stdout=log, stderr=subprocess.STDOUT,
    )
    started = dt.datetime.now(dt.UTC).isoformat()
    try:
        old_ctx = client_context(root_a, client_a_chain, client_a_key)
        old_serial = wait_handshake(http_port, old_ctx)
        if health(http_port, old_ctx) != 200:
            raise AssertionError("baseline client failed health over mTLS")

        # Intermediate rotation under root A. Root A is already trusted; the new
        # client only needs to present intermediate B in its chain. No LEVEE
        # config change is required for this phase.
        intermediate_b, intermediate_b_key = make_intermediate(
            work, "intermediate-b", root_a, root_a_key,
        )
        server_b, server_b_key = make_leaf(
            work, "server-b", intermediate_b, intermediate_b_key, server=True,
        )
        client_b, client_b_key = make_leaf(
            work, "client-b", intermediate_b, intermediate_b_key, server=False,
            uri_san="spiffe://levee/tenant/default/service/opsmesh",
        )
        server_b_chain_src = chain_file(work, "server-b", server_b, intermediate_b)
        client_b_chain = chain_file(work, "client-b", client_b, intermediate_b)
        new_intermediate_ctx = client_context(root_a, client_b_chain, client_b_key)
        wait_health(http_port, new_intermediate_ctx, timeout=15)
        if health(http_port, old_ctx) != 200:
            raise AssertionError("old client failed after intermediate rotation")

        rotate(work, server_b_chain_src, server_a_chain, server_b_key, server_a_key)
        serial_b = serial(server_b)
        wait_serial(http_port, new_intermediate_ctx, serial_b, timeout=15)
        if health(http_port, new_intermediate_ctx) != 200:
            raise AssertionError("health failed after server chain rotation (intermediate B)")
        if health(http_port, old_ctx) != 200:
            raise AssertionError("old client failed after server chain rotation (intermediate B)")

        # Root rotation. Root B signs intermediate C; intermediate C signs a new
        # server and client leaf.
        root_b, root_b_key = make_root(work, "root-b")
        intermediate_c, intermediate_c_key = make_intermediate(
            work, "intermediate-c", root_b, root_b_key,
        )
        server_c, server_c_key = make_leaf(
            work, "server-c", intermediate_c, intermediate_c_key, server=True,
        )
        client_c, client_c_key = make_leaf(
            work, "client-c", intermediate_c, intermediate_c_key, server=False,
            uri_san="spiffe://levee/tenant/default/service/opsmesh",
        )
        server_c_chain_src = chain_file(work, "server-c", server_c, intermediate_c)
        client_c_chain = chain_file(work, "client-c", client_c, intermediate_c)
        root_a_client_c_ctx = client_context(root_a, client_c_chain, client_c_key)
        root_b_ctx = client_context(root_b, client_c_chain, client_c_key)

        # The server is still chained to root A here. Use a client context that
        # trusts root A for server verification, so a rejection cannot be
        # misattributed to an untrusted server chain.
        rejected = False
        try:
            if health(http_port, root_a_client_c_ctx) != 200:
                rejected = True
        except (ssl.SSLError, ConnectionError, OSError):
            rejected = True
        if not rejected:
            raise AssertionError("root B client was accepted before root B was trusted")

        ca_bundle.write_bytes(root_a.read_bytes() + root_b.read_bytes())
        wait_health(http_port, root_a_client_c_ctx, timeout=15)
        if health(http_port, old_ctx) != 200:
            raise AssertionError("old client failed during root overlap")

        rotate(work, server_c_chain_src, server_a_chain, server_c_key, server_a_key)
        serial_c = serial(server_c)
        root_overlap = work / "root-overlap.pem"
        root_overlap.write_bytes(root_a.read_bytes() + root_b.read_bytes())
        overlap_ctx = client_context(root_overlap, client_c_chain, client_c_key)
        old_overlap_ctx = client_context(root_overlap, client_a_chain, client_a_key)
        wait_serial(http_port, overlap_ctx, serial_c, timeout=15)
        if health(http_port, old_overlap_ctx) != 200:
            raise AssertionError("old client failed after server root rotation")

        ca_bundle.write_bytes(root_b.read_bytes())
        old_root_b_ctx = client_context(root_b, client_a_chain, client_a_key)
        wait_rejected(http_port, old_root_b_ctx, timeout=15)
        wait_health(http_port, root_b_ctx, timeout=15)
        if health(http_port, root_b_ctx) != 200:
            raise AssertionError("new root client failed after convergence")

        receipt = {
            "scenario": "ca_hierarchy_staging_rotation",
            "result": "passed",
            "started_at": started,
            "finished_at": dt.datetime.now(dt.UTC).isoformat(),
            "pki": {
                "trust_anchor": "root-a (two-tier: root -> intermediate -> leaf)",
                "server_chain": "leaf + intermediate",
                "client_chain": "leaf + intermediate",
            },
            "phases": [
                {
                    "phase": "baseline_root_a",
                    "old_client": "accepted",
                    "root_b_client": "rejected",
                    "server_serial": old_serial,
                },
                {
                    "phase": "intermediate_rotation_under_root_a",
                    "old_client": "accepted",
                    "new_intermediate_client": "accepted",
                    "trust_store_changed": False,
                    "server_serial": serial_b,
                },
                {
                    "phase": "root_overlap_a_plus_b",
                    "old_client": "accepted",
                    "new_root_client": "accepted",
                    "server_serial": serial_c,
                },
                {
                    "phase": "root_b_only",
                    "old_client": "rejected",
                    "new_root_client": "accepted",
                    "server_serial": serial_c,
                },
            ],
        }
        (evidence / "ca-hierarchy-rotation.json").write_text(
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
        print(f"CA hierarchy staging lab failed: {exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())

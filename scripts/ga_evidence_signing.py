#!/usr/bin/env python3
"""ga_evidence_signing.py — offline Ed25519 keygen / sign / verify for GA evidence.

The GA entry gate (scripts/check_ga_gate.py) refuses an external-evidence
declaration unless a detached Ed25519 signature over the exact evidence file
bytes verifies against the committed public key
(docs/ga-evidence-pubkey.ed25519). The private key is held by the GA decision
owner and must never be committed or shared with an agent: that separation is
the point — a shared GitHub token cannot manufacture a closing declaration.

Usage:
    # one-time (owner, on a trusted terminal): generate a PASSPHRASE-PROTECTED
    # keypair; commit only the public half
    GA_EVIDENCE_KEY_PASSWORD='<passphrase>' python scripts/ga_evidence_signing.py keygen --out ~/.levee-ga
    cp ~/.levee-ga/ga-evidence-pubkey.ed25519 docs/ga-evidence-pubkey.ed25519

    # when closing the evidence: edit the JSON, then sign its exact bytes
    GA_EVIDENCE_KEY_PASSWORD='<passphrase>' python scripts/ga_evidence_signing.py sign \\
        --key ~/.levee-ga/ga-evidence-ed25519.key --evidence ga-evidence.json

    # standalone check (the same verification the gate runs)
    python scripts/ga_evidence_signing.py verify --pubkey docs/ga-evidence-pubkey.ed25519 \\
        --evidence ga-evidence.json --sig ga-evidence.json.sig

The private key MUST be encrypted: `keygen` refuses to run without
GA_EVIDENCE_KEY_PASSWORD (exit 2), and `sign` refuses keys whose PEM is not an
ENCRYPTED PRIVATE KEY. An unencrypted key on a host that also runs agents is
readable by them — the earlier rc.6 key was rotated for exactly that reason.
The passphrase should be entered per invocation (or injected by a secret
manager), not left in a persistent shell profile. Refuses to overwrite an
existing key.

Exit codes: 0 = ok; 1 = verification failed; 2 = usage / I/O error.
"""
from __future__ import annotations

import argparse
import base64
import os
import sys
from pathlib import Path


def _crypto():
    try:
        from cryptography.hazmat.primitives import serialization
        from cryptography.hazmat.primitives.asymmetric.ed25519 import (
            Ed25519PrivateKey,
            Ed25519PublicKey,
        )
        from cryptography.exceptions import InvalidSignature
    except ImportError as exc:  # pragma: no cover - environment failure
        raise SystemExit(f"ga_evidence_signing: Python package 'cryptography' is required: {exc}") from exc
    return serialization, Ed25519PrivateKey, Ed25519PublicKey, InvalidSignature


def _password() -> bytes | None:
    raw = os.environ.get("GA_EVIDENCE_KEY_PASSWORD")
    return raw.encode("utf-8") if raw else None


def public_key_b64(private_key) -> str:
    """The committed form of the public key: base64 of the raw 32 bytes."""
    serialization, _priv, _pub, _inv = _crypto()
    raw = private_key.public_key().public_bytes(serialization.Encoding.Raw, serialization.PublicFormat.Raw)
    return base64.b64encode(raw).decode("ascii")


def generate_keypair(out_dir: Path) -> tuple[Path, Path]:
    """Generate a passphrase-encrypted Ed25519 keypair. Refuses to overwrite
    existing files and refuses to write an unencrypted private key."""
    serialization, Ed25519PrivateKey, _pub, _inv = _crypto()
    password = _password()
    if password is None:
        raise ValueError(
            "keygen requires GA_EVIDENCE_KEY_PASSWORD: refusing to write an unencrypted private key"
        )
    out_dir = out_dir.expanduser()
    out_dir.mkdir(parents=True, exist_ok=True)
    key_path = out_dir / "ga-evidence-ed25519.key"
    pub_path = out_dir / "ga-evidence-pubkey.ed25519"
    for path in (key_path, pub_path):
        if path.exists():
            raise FileExistsError(f"refusing to overwrite existing key material: {path}")

    private_key = Ed25519PrivateKey.generate()
    encryption = serialization.BestAvailableEncryption(password)
    pem = private_key.private_bytes(
        serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8, encryption
    )
    # O_EXCL: the exclusive create is the race-safe version of the exists check.
    fd = os.open(key_path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    try:
        os.write(fd, pem)
    finally:
        os.close(fd)
    pub_path.write_text(public_key_b64(private_key) + "\n", encoding="utf-8")
    return key_path, pub_path


def sign_evidence(key_path: Path, evidence_path: Path, sig_path: Path | None = None) -> Path:
    """Sign the evidence file's exact bytes; writes base64 signature to sig_path."""
    serialization, _priv, _pub, _inv = _crypto()
    key_path = key_path.expanduser()
    evidence_path = evidence_path.expanduser()
    sig_path = (sig_path or evidence_path.with_name(evidence_path.name + ".sig")).expanduser()
    password = _password()
    if password is None:
        raise ValueError("sign requires GA_EVIDENCE_KEY_PASSWORD to unlock the encrypted private key")
    pem = key_path.read_bytes()
    if b"BEGIN ENCRYPTED PRIVATE KEY" not in pem:
        raise ValueError(
            "refusing to sign with an unencrypted private key; regenerate it with GA_EVIDENCE_KEY_PASSWORD set"
        )
    key = serialization.load_pem_private_key(pem, password=password)
    signature = key.sign(evidence_path.read_bytes())
    sig_path.write_text(base64.b64encode(signature).decode("ascii") + "\n", encoding="utf-8")
    return sig_path


def verify_signature(pubkey_path: Path, evidence_path: Path, sig_path: Path) -> None:
    """Raise ValueError with a readable reason when the signature does not verify."""
    _ser, _priv, Ed25519PublicKey, InvalidSignature = _crypto()
    pubkey_path = pubkey_path.expanduser()
    evidence_path = evidence_path.expanduser()
    sig_path = sig_path.expanduser()
    try:
        raw = base64.b64decode(pubkey_path.read_text(encoding="utf-8").strip(), validate=True)
    except (OSError, ValueError) as exc:
        raise ValueError(f"public key unreadable: {pubkey_path}: {exc}") from exc
    if len(raw) != 32:
        raise ValueError(f"public key must be 32 raw Ed25519 bytes (base64), got {len(raw)}")
    try:
        sig = base64.b64decode(sig_path.read_text(encoding="utf-8").strip(), validate=True)
    except (OSError, ValueError) as exc:
        raise ValueError(f"signature unreadable: {sig_path}: {exc}") from exc
    try:
        Ed25519PublicKey.from_public_bytes(raw).verify(sig, evidence_path.read_bytes())
    except InvalidSignature as exc:
        raise ValueError("signature does not verify (evidence modified or wrong key)") from exc


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Offline Ed25519 signing for LEVEE GA evidence.")
    sub = parser.add_subparsers(dest="command", required=True)

    p_keygen = sub.add_parser("keygen", help="generate an Ed25519 keypair (refuses to overwrite)")
    p_keygen.add_argument("--out", required=True, help="output directory for the keypair")

    p_sign = sub.add_parser("sign", help="sign an evidence JSON file")
    p_sign.add_argument("--key", required=True, help="private key PEM (never commit this)")
    p_sign.add_argument("--evidence", required=True, help="evidence JSON file")
    p_sign.add_argument("--sig", help="signature output (default: <evidence>.sig)")

    p_verify = sub.add_parser("verify", help="verify a detached signature")
    p_verify.add_argument("--pubkey", required=True, help="committed public key (base64 raw 32 bytes)")
    p_verify.add_argument("--evidence", required=True, help="evidence JSON file")
    p_verify.add_argument("--sig", required=True, help="detached signature file")

    args = parser.parse_args(argv)
    try:
        if args.command == "keygen":
            if _password() is None:
                print(
                    "error: keygen requires GA_EVIDENCE_KEY_PASSWORD "
                    "(refusing to write an unencrypted private key)",
                    file=sys.stderr,
                )
                return 2
            key_path, pub_path = generate_keypair(Path(args.out))
            print(f"private key: {key_path}  (encrypted; keep offline; never commit)")
            print(f"public key:  {pub_path}  (commit as docs/ga-evidence-pubkey.ed25519)")
            return 0
        if args.command == "sign":
            try:
                sig = sign_evidence(Path(args.key), Path(args.evidence), Path(args.sig) if args.sig else None)
            except ValueError as exc:
                print(f"error: {exc}", file=sys.stderr)
                return 2
            print(f"wrote signature: {sig}")
            return 0
        verify_signature(Path(args.pubkey), Path(args.evidence), Path(args.sig))
        print("signature OK")
        return 0
    except FileExistsError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 2
    except ValueError as exc:
        print(f"verification failed: {exc}", file=sys.stderr)
        return 1
    except OSError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    raise SystemExit(main())

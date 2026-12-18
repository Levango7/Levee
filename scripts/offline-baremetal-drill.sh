#!/usr/bin/env bash
# offline-baremetal-drill.sh — real release/install/upgrade acceptance in a
# disposable systemd container. Build the fixture online; the acceptance
# container always runs with Docker networking disabled.
set -Eeuo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OLD_ARCHIVE=""
NEW_ARCHIVE=""
NEW_BINARY=""
EXPECT_OLD=""
EXPECT_NEW=""
IMAGE="levee-baremetal-acceptance:local"
OUTDIR="${TMPDIR:-/tmp}/levee-offline-baremetal-drill-$(date +%Y%m%d-%H%M%S)-$$"
CHECKSUM_FILES=()

usage() {
  cat <<'EOF'
Usage:
  scripts/offline-baremetal-drill.sh --old-archive OLD.tar.gz \
    --new-archive NEW.tar.gz --checksums OLD-checksums.txt \
    --checksums NEW-checksums.txt [--outdir DIR]

  scripts/offline-baremetal-drill.sh --old-archive OLD.tar.gz \
    --new-binary ./levee --expect-new DEV_VERSION \
    --checksums OLD-checksums.txt [--outdir DIR]

Every supplied release archive must have exactly one matching SHA-256 entry in
the supplied checksum file(s). --expect-old/--expect-new override the version
inferred from archive names; --expect-new is required for a local binary.
The fixture image build is the online phase. Installation and upgrade execute
in a new Docker container with --network none. Evidence is never deleted.
EOF
}

fail() { echo "offline-drill: $*" >&2; exit 1; }

while (($#)); do
  case "$1" in
    --old-archive) OLD_ARCHIVE="${2:?missing value for --old-archive}"; shift 2 ;;
    --new-archive) NEW_ARCHIVE="${2:?missing value for --new-archive}"; shift 2 ;;
    --new-binary) NEW_BINARY="${2:?missing value for --new-binary}"; shift 2 ;;
    --expect-old) EXPECT_OLD="${2:?missing value for --expect-old}"; shift 2 ;;
    --expect-new) EXPECT_NEW="${2:?missing value for --expect-new}"; shift 2 ;;
    --checksums) CHECKSUM_FILES+=("${2:?missing value for --checksums}"); shift 2 ;;
    --image) IMAGE="${2:?missing value for --image}"; shift 2 ;;
    --outdir) OUTDIR="${2:?missing value for --outdir}"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) fail "unknown argument: $1" ;;
  esac
done

[[ -n "$OLD_ARCHIVE" ]] || fail "--old-archive is required"
[[ -f "$OLD_ARCHIVE" ]] || fail "old archive not found: $OLD_ARCHIVE"
if [[ -n "$NEW_ARCHIVE" && -n "$NEW_BINARY" ]] || [[ -z "$NEW_ARCHIVE" && -z "$NEW_BINARY" ]]; then
  fail "choose exactly one of --new-archive or --new-binary"
fi
[[ -z "$NEW_ARCHIVE" || -f "$NEW_ARCHIVE" ]] || fail "new archive not found: $NEW_ARCHIVE"
[[ -z "$NEW_BINARY" || -f "$NEW_BINARY" ]] || fail "new binary not found: $NEW_BINARY"
[[ -z "$NEW_BINARY" || -n "$EXPECT_NEW" ]] || fail "--expect-new is required with --new-binary"
((${#CHECKSUM_FILES[@]} > 0)) || fail "at least one --checksums file is required"
for file in "${CHECKSUM_FILES[@]}"; do
  [[ -f "$file" ]] || fail "checksum file not found: $file"
done
for tool in docker sha256sum tar; do
  command -v "$tool" >/dev/null 2>&1 || fail "required tool not found: $tool"
done
[[ "$(docker version --format '{{.Server.Os}}/{{.Server.Arch}}')" == "linux/amd64" ]] \
  || fail "the acceptance fixture currently requires a linux/amd64 Docker server"

archive_version() {
  local base
  base="$(basename "$1")"
  [[ "$base" =~ ^levee_(.+)_linux_amd64\.tar\.gz$ ]] \
    || fail "archive name must be levee_VERSION_linux_amd64.tar.gz: $base"
  printf '%s\n' "${BASH_REMATCH[1]}"
}

verify_archive() {
  local archive="$1" base expected actual count file
  base="$(basename "$archive")"
  expected="$(awk -v wanted="$base" '
    { name=$2; sub(/^\*/, "", name); if (name == wanted) print $1 }
  ' "${CHECKSUM_FILES[@]}")"
  count="$(printf '%s\n' "$expected" | sed '/^$/d' | wc -l)"
  [[ "$count" -eq 1 ]] || fail "want exactly one SHA-256 entry for $base, found $count"
  [[ "$expected" =~ ^[0-9a-fA-F]{64}$ ]] || fail "invalid SHA-256 for $base"
  actual="$(sha256sum "$archive" | awk '{print $1}')"
  [[ "${actual,,}" == "${expected,,}" ]] \
    || fail "SHA-256 mismatch for $base: expected $expected, got $actual"
  printf '%s  %s  VERIFIED\n' "$actual" "$base" | tee -a "$OUTDIR/sha256-verification.txt"
}

mkdir -p "$OUTDIR"
exec > >(tee -a "$OUTDIR/host.log") 2>&1
: > "$OUTDIR/sha256-verification.txt"
echo "offline-drill: evidence directory: $OUTDIR"
verify_archive "$OLD_ARCHIVE"
[[ -n "$EXPECT_OLD" ]] || EXPECT_OLD="$(archive_version "$OLD_ARCHIVE")"
if [[ -n "$NEW_ARCHIVE" ]]; then
  verify_archive "$NEW_ARCHIVE"
  [[ -n "$EXPECT_NEW" ]] || EXPECT_NEW="$(archive_version "$NEW_ARCHIVE")"
else
  sha256sum "$NEW_BINARY" | tee -a "$OUTDIR/local-new-binary.sha256"
fi
[[ "$EXPECT_OLD" != "$EXPECT_NEW" ]] || fail "old and new expected versions must differ"

STAGE="$OUTDIR/stage"
mkdir -p "$STAGE/old" "$STAGE/new"
tar -xzf "$OLD_ARCHIVE" -C "$STAGE/old" levee
if [[ -n "$NEW_ARCHIVE" ]]; then
  tar -xzf "$NEW_ARCHIVE" -C "$STAGE/new" levee
else
  cp "$NEW_BINARY" "$STAGE/new/levee"
fi
chmod 0755 "$STAGE/old/levee" "$STAGE/new/levee"
for required in \
  deploy/baremetal/install.sh \
  deploy/systemd/levee.service \
  deploy/systemd/levee-web.service \
  config.example.yaml; do
  [[ -f "$ROOT/$required" ]] || fail "required installer input is missing: $ROOT/$required"
done

CONTAINER="levee-offline-acceptance-$$"
cleanup() {
  rc=$?
  trap - EXIT
  if docker container inspect "$CONTAINER" >/dev/null 2>&1; then
    # Keep the exit reason, not just "is not running": a systemd fixture that
    # dies before the first exec is a fixture problem, not a LEVEE failure.
    docker inspect "$CONTAINER" > "$OUTDIR/container-inspect.json" 2>&1 || true
    docker logs --timestamps "$CONTAINER" > "$OUTDIR/container.log" 2>&1 || true
    docker cp "$CONTAINER:/opt/evidence/." "$OUTDIR/" >/dev/null 2>&1 || true
    docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
  fi
  echo "offline-drill: evidence retained at $OUTDIR"
  exit "$rc"
}
trap cleanup EXIT

# This is the only phase permitted to use the network (base image/packages).
docker build -f "$ROOT/deploy/baremetal/Dockerfile.acceptance" \
  -t "$IMAGE" "$ROOT/deploy/baremetal"

docker run -d --name "$CONTAINER" --hostname levee-offline \
  --network none --cgroupns=host --privileged \
  --tmpfs /run --tmpfs /run/lock \
  -v /sys/fs/cgroup:/sys/fs/cgroup:rw \
  "$IMAGE" >/dev/null
[[ "$(docker inspect -f '{{.HostConfig.NetworkMode}}' "$CONTAINER")" == "none" ]] \
  || fail "acceptance container network is not disabled"

for _ in $(seq 1 60); do
  if docker exec "$CONTAINER" systemctl is-system-running --quiet 2>/dev/null; then
    break
  fi
  # "degraded" is still a running systemd and is recorded as evidence.
  if docker exec "$CONTAINER" systemctl is-system-running 2>/dev/null | grep -q degraded; then
    break
  fi
  sleep 1
done

docker inspect -f '{{.State.Status}} exit={{.State.ExitCode}} oom={{.State.OOMKilled}} error={{.State.Error}}' \
  "$CONTAINER" > "$OUTDIR/container-state.txt" 2>&1 || true
docker exec "$CONTAINER" systemctl is-system-running > "$OUTDIR/systemd-state.txt" 2>&1 || true

docker exec "$CONTAINER" mkdir -p \
  /opt/levee-kit/deploy/systemd /opt/levee-input/old /opt/levee-input/new \
  /opt/acceptance /opt/evidence
docker cp "$ROOT/deploy/baremetal/install.sh" "$CONTAINER:/opt/levee-kit/install.sh"
docker cp "$ROOT/config.example.yaml" "$CONTAINER:/opt/levee-kit/config.example.yaml"
docker cp "$ROOT/deploy/systemd/levee.service" "$CONTAINER:/opt/levee-kit/deploy/systemd/levee.service"
docker cp "$ROOT/deploy/systemd/levee-web.service" "$CONTAINER:/opt/levee-kit/deploy/systemd/levee-web.service"
# 旧版本必须用它自己那个年代的配置模板：新版模板里的零值/空值在旧二进制的
# 校验规则下可能直接 invalid。升级阶段再让新二进制读这份旧配置，才是真实的
# 向后兼容检验。模板由 workflow 用 `git show <old_tag>:config.example.yaml` 提供。
if [[ -f "$(dirname "$OLD_ARCHIVE")/config.example.yaml" ]]; then
  docker exec "$CONTAINER" cp -a /opt/levee-kit /opt/levee-kit-old
  docker cp "$(dirname "$OLD_ARCHIVE")/config.example.yaml" \
    "$CONTAINER:/opt/levee-kit-old/config.example.yaml"
fi
docker cp "$STAGE/old/levee" "$CONTAINER:/opt/levee-input/old/levee"
docker cp "$STAGE/new/levee" "$CONTAINER:/opt/levee-input/new/levee"

GUEST_SCRIPT="$OUTDIR/guest-drill.sh"
cat > "$GUEST_SCRIPT" <<'GUEST'
#!/usr/bin/env bash
set -Eeuo pipefail
exec > >(tee -a /opt/evidence/drill.log) 2>&1

finish() {
  rc=$?
  trap - EXIT
  {
    echo "exit_code=$rc"
    date -u +finished_at=%Y-%m-%dT%H:%M:%SZ
  } | tee -a /opt/evidence/summary.txt
  systemctl status levee levee-web --no-pager > /opt/evidence/final-systemctl-status.txt 2>&1 || true
  journalctl -u levee -u levee-web -n 120 --no-pager > /opt/evidence/final-journal.txt 2>&1 || true
  exit "$rc"
}
trap finish EXIT

fail() { echo "ASSERTION FAILED: $*" >&2; exit 1; }
record() { echo "$*" | tee -a /opt/evidence/summary.txt; }
assert_file_hash() {
  local label="$1" file="$2" expected="$3" actual
  actual="$(sha256sum "$file" | awk '{print $1}')"
  [[ "$actual" == "$expected" ]] || fail "$label changed: expected $expected, got $actual"
  record "$label-preserved=$actual"
}

assert_version() {
  local phase="$1" binary="$2" expected="$3" output
  output="$($binary version 2>&1)"
  printf '%s\n' "$output" > "/opt/evidence/$phase-version.txt"
  [[ "$output" == *"$expected"* ]] || fail "$phase version does not contain $expected: $output"
  record "$phase-version=$expected"
}

wait_and_assert() {
  local phase="$1" ready=0
  for _ in $(seq 1 60); do
    if systemctl is-active --quiet levee && systemctl is-active --quiet levee-web \
      && curl -fsS --max-time 3 http://127.0.0.1:8080/healthz >/dev/null \
      && curl -fsS --max-time 3 http://127.0.0.1:8081/ >/dev/null; then
      ready=1
      break
    fi
    sleep 1
  done
  [[ "$ready" -eq 1 ]] || fail "$phase services/HTTP endpoints did not become ready"
  systemctl is-active levee | tee "/opt/evidence/$phase-api-unit.txt"
  systemctl is-active levee-web | tee "/opt/evidence/$phase-web-unit.txt"
  curl -fsS http://127.0.0.1:8080/healthz | tee "/opt/evidence/$phase-healthz.json"
  curl -fsS http://127.0.0.1:8081/ -o "/opt/evidence/$phase-ui.html"
  [[ -s "/opt/evidence/$phase-ui.html" ]] || fail "$phase UI response is empty"
  runuser -u levee -- /usr/local/bin/levee -c /etc/levee/config.yaml system doctor \
    2>&1 | tee "/opt/evidence/$phase-doctor.txt"
  record "$phase-units=active,active"
  record "$phase-http=healthz-ok,ui-ok"
  record "$phase-doctor=ok"
}

echo "== offline network fact =="
cat /proc/net/route /proc/net/ipv6_route > /opt/evidence/network-routes.txt
if curl -fsS --connect-timeout 2 --max-time 4 https://example.com/ >/dev/null 2>&1; then
  fail "external network unexpectedly works in the offline container"
else
  record "external-network=unreachable"
fi

OLD_VERSION_OUTPUT="$(/opt/levee-input/old/levee version 2>&1)"
NEW_VERSION_OUTPUT="$(/opt/levee-input/new/levee version 2>&1)"
[[ "$OLD_VERSION_OUTPUT" == *"$EXPECT_OLD"* ]] || fail "old archive version mismatch: $OLD_VERSION_OUTPUT"
[[ "$NEW_VERSION_OUTPUT" == *"$EXPECT_NEW"* ]] || fail "new binary version mismatch: $NEW_VERSION_OUTPUT"
[[ "$OLD_VERSION_OUTPUT" != "$NEW_VERSION_OUTPUT" ]] || fail "old and new version outputs are identical"
printf '%s\n' "$OLD_VERSION_OUTPUT" > /opt/evidence/input-old-version.txt
printf '%s\n' "$NEW_VERSION_OUTPUT" > /opt/evidence/input-new-version.txt

echo "== old install and idempotent rerun =="
OLD_SRC=/opt/levee-kit
if [[ -f /opt/levee-kit-old/config.example.yaml ]]; then
  OLD_SRC=/opt/levee-kit-old
  echo "old install uses the template from the old release tag"
fi
sh "$OLD_SRC/install.sh" --binary /opt/levee-input/old/levee --src "$OLD_SRC" \
  2>&1 | tee /opt/evidence/old-install-1.log
OLD_CONFIG_HASH="$(sha256sum /etc/levee/config.yaml | awk '{print $1}')"
OLD_ENV_TEMPLATE_HASH="$(sha256sum /etc/levee/levee.env | awk '{print $1}')"
sh "$OLD_SRC/install.sh" --binary /opt/levee-input/old/levee --src "$OLD_SRC" \
  2>&1 | tee /opt/evidence/old-install-2-idempotent.log
assert_file_hash old-rerun-config /etc/levee/config.yaml "$OLD_CONFIG_HASH"
assert_file_hash old-rerun-env /etc/levee/levee.env "$OLD_ENV_TEMPLATE_HASH"

umask 077
cat > /etc/levee/levee.env <<'ENV'
LEVEE_SERVE_EXTRA=--auth-token acceptance=offline-acceptance-token
LEVEE_MASTER_PASSWORD=offline-acceptance-master-password-not-for-production
LEVEE_AUDIT_HMAC_KEY=offline-acceptance-audit-key-not-for-production
ENV
systemctl daemon-reload
systemctl enable --now levee levee-web
wait_and_assert old
assert_version old-installed /usr/local/bin/levee "$EXPECT_OLD"

SENTINEL_NAME="offline-acceptance-sentinel"
runuser -u levee -- env \
  LEVEE_MASTER_PASSWORD=offline-acceptance-master-password-not-for-production \
  /usr/local/bin/levee -c /etc/levee/config.yaml secret add \
  --name "$SENTINEL_NAME" --type ssh_password \
  --value '{"username":"offline","password":"not-a-real-credential"}' \
  2>&1 | tee /opt/evidence/old-sentinel-add.txt
runuser -u levee -- env \
  LEVEE_MASTER_PASSWORD=offline-acceptance-master-password-not-for-production \
  /usr/local/bin/levee -c /etc/levee/config.yaml secret show --name "$SENTINEL_NAME" \
  2>&1 | tee /opt/evidence/old-sentinel-show.txt
grep -q "$SENTINEL_NAME" /opt/evidence/old-sentinel-show.txt || fail "old sentinel was not persisted"

OLD_CONFIG_HASH="$(sha256sum /etc/levee/config.yaml | awk '{print $1}')"
OLD_ENV_HASH="$(sha256sum /etc/levee/levee.env | awk '{print $1}')"
systemctl stop levee-web levee
cp -a /var/lib/levee /opt/evidence/pre-upgrade-data

echo "== new upgrade and idempotent rerun =="
sh /opt/levee-kit/install.sh --binary /opt/levee-input/new/levee --src /opt/levee-kit \
  2>&1 | tee /opt/evidence/new-install-1-upgrade.log
sh /opt/levee-kit/install.sh --binary /opt/levee-input/new/levee --src /opt/levee-kit \
  2>&1 | tee /opt/evidence/new-install-2-idempotent.log
assert_file_hash upgrade-config /etc/levee/config.yaml "$OLD_CONFIG_HASH"
assert_file_hash upgrade-env /etc/levee/levee.env "$OLD_ENV_HASH"
systemctl daemon-reload
systemctl start levee levee-web
wait_and_assert new
assert_version new-installed /usr/local/bin/levee "$EXPECT_NEW"
runuser -u levee -- env \
  LEVEE_MASTER_PASSWORD=offline-acceptance-master-password-not-for-production \
  /usr/local/bin/levee -c /etc/levee/config.yaml secret show --name "$SENTINEL_NAME" \
  2>&1 | tee /opt/evidence/new-sentinel-show.txt
grep -q "$SENTINEL_NAME" /opt/evidence/new-sentinel-show.txt || fail "sentinel did not survive upgrade"
record "persistent-sentinel=$SENTINEL_NAME"
record "idempotent-reruns=old-and-new-ok"
record "acceptance=PASS"
GUEST

docker cp "$GUEST_SCRIPT" "$CONTAINER:/opt/acceptance/guest-drill.sh"
docker exec \
  -e EXPECT_OLD="$EXPECT_OLD" \
  -e EXPECT_NEW="$EXPECT_NEW" \
  "$CONTAINER" bash /opt/acceptance/guest-drill.sh

echo "offline-drill: PASS"

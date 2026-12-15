#!/usr/bin/env bash
# Reproducible MySQL pilot: SQL review -> plan -> 2-person approval -> apply ->
# rollback -> audit. All credentials come from environment variables; nothing
# is written to this repository except the demo inputs themselves.
set -euo pipefail
cd "$(dirname "$0")"

: "${DEMO_DB_ROOT_PASSWORD:?set DEMO_DB_ROOT_PASSWORD}"
: "${DEMO_SSH_PASSWORD:?set DEMO_SSH_PASSWORD}"
: "${LEVEE_MASTER_PASSWORD:?set LEVEE_MASTER_PASSWORD}"
: "${LEVEE_AUDIT_HMAC_KEY:?set LEVEE_AUDIT_HMAC_KEY}"
case "$DEMO_DB_ROOT_PASSWORD$DEMO_SSH_PASSWORD" in
  *[!0-9A-Fa-f]*)
    echo "DEMO_DB_ROOT_PASSWORD and DEMO_SSH_PASSWORD must be hexadecimal (use openssl rand -hex)" >&2
    exit 2
    ;;
esac

BIN="${LEVEE_BIN:-../../levee}"
if [ ! -x "$BIN" ]; then
  BIN="${LEVEE_BIN:-../../levee.exe}"
fi
if [ ! -x "$BIN" ]; then
  echo "LEVEE_BIN must point to a built levee binary" >&2
  exit 2
fi

DEMO_WORK="${DEMO_WORK:-${TMPDIR:-/tmp}/levee-mysql-demo}"
case "$DEMO_WORK" in
  /*/levee-mysql-demo) ;;
  *)
    echo "DEMO_WORK must be an absolute path ending in /levee-mysql-demo" >&2
    exit 2
    ;;
esac
export LEVEE_SERVER_DATA_DIR="$DEMO_WORK/data"
export LEVEE_ENGINE_SNAPSHOT_DIR="$DEMO_WORK/snapshots"
export LEVEE_CHANNEL_SSH_KNOWN_HOSTS="$DEMO_WORK/known_hosts"
export LEVEE_CHANNEL_SSH_STRICT_HOST_CHECK=true
export LEVEE_AUDIT_HMAC_KEY
rm -rf -- "$DEMO_WORK"
mkdir -p "$LEVEE_SERVER_DATA_DIR" "$LEVEE_ENGINE_SNAPSHOT_DIR"
export LEVEE_ACTOR="${LEVEE_ACTOR:-demo-operator}"

# The compose project is disposable: the DB and SSH target are recreated on
# every run, and the trap always removes their containers/volumes, including
# a partially successful startup.
trap 'docker compose down -v' EXIT
docker compose up -d --build

# Wait until the target's entrypoint has seeded the database. A loop that
# merely exhausts its attempts is not a readiness check, so fail explicitly.
db_ready=0
for _ in $(seq 1 60); do
  if docker compose exec -T target sh -c 'test -f /root/.my.cnf && mysql --defaults-file=/root/.my.cnf -e "SELECT 1" >/dev/null 2>&1' >/dev/null 2>&1; then
    db_ready=1
    break
  fi
  sleep 2
done
if [ "$db_ready" -ne 1 ]; then
  echo "MySQL did not become ready; container logs follow." >&2
  docker compose logs --no-color --tail=80 db target >&2
  exit 1
fi

# Keep host-key verification enabled, but pin the demo target in a disposable
# known_hosts file. A successful scan is also the SSH readiness probe: pgrep
# can see sshd before its listener is bound, and keyscan may return without a
# key, so neither an sshd process nor keyscan's exit status alone is enough.
ssh_ready=0
for _ in $(seq 1 60); do
  if ssh-keyscan -T 2 -p 2222 127.0.0.1 > "$LEVEE_CHANNEL_SSH_KNOWN_HOSTS.tmp" 2>/dev/null &&
    [ -s "$LEVEE_CHANNEL_SSH_KNOWN_HOSTS.tmp" ]; then
    mv "$LEVEE_CHANNEL_SSH_KNOWN_HOSTS.tmp" "$LEVEE_CHANNEL_SSH_KNOWN_HOSTS"
    ssh_ready=1
    break
  fi
  sleep 1
done
if [ "$ssh_ready" -ne 1 ]; then
  echo "SSH host key was not available on 127.0.0.1:2222; target logs follow." >&2
  docker compose logs --no-color --tail=80 target >&2
  exit 1
fi

"$BIN" target import --file hosts.yaml
printf '{"username":"root","password":"%s"}\n' "$DEMO_SSH_PASSWORD" |
  "$BIN" secret add --name demo-ssh --type ssh_password --value-stdin
"$BIN" template create --name orders-schema --content "$(cat workflow.yaml)"

RUN_ID=$("$BIN" new orders-schema | awk '/^run_id:/{print $2}')
echo "run_id=$RUN_ID"
test -n "$RUN_ID"

"$BIN" plan "$RUN_ID" --targets 127.0.0.1
"$BIN" approve "$RUN_ID" --as alice
"$BIN" approve "$RUN_ID" --as bob
demo_mysql() {
  # Git Bash otherwise rewrites the container's /root path to a Windows path.
  MSYS_NO_PATHCONV=1 docker compose exec -T target mysql --defaults-file=/root/.my.cnf \
    --protocol=TCP --host=db --database=demo --batch --skip-column-names "$@"
}

"$BIN" apply "$RUN_ID" --engine-enabled
columns_after_apply="$(demo_mysql -e "SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA='demo' AND TABLE_NAME='orders_legacy' AND COLUMN_NAME='rollout_batch';")"
rows_after_apply="$(demo_mysql -e "SELECT COUNT(*) FROM orders_legacy;")"
echo "after apply: rollout_batch_columns=$columns_after_apply rows=$rows_after_apply"
test "$columns_after_apply" = "1"
test "$rows_after_apply" = "2"

"$BIN" rollback "$RUN_ID"
columns_after_rollback="$(demo_mysql -e "SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA='demo' AND TABLE_NAME='orders_legacy' AND COLUMN_NAME='rollout_batch';")"
rows_after_rollback="$(demo_mysql -e "SELECT COUNT(*) FROM orders_legacy;")"
echo "after rollback: rollout_batch_columns=$columns_after_rollback rows=$rows_after_rollback"
test "$columns_after_rollback" = "0"
test "$rows_after_rollback" = "2"

"$BIN" audit verify "$RUN_ID"
"$BIN" audit export "$RUN_ID"
echo "PILOT_MYSQL_DEMO_PASS run_id=$RUN_ID"

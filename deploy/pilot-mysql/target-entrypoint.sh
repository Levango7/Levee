#!/usr/bin/env bash
set -euo pipefail

: "${DEMO_DB_ROOT_PASSWORD:?set DEMO_DB_ROOT_PASSWORD}"
: "${DEMO_SSH_PASSWORD:?set DEMO_SSH_PASSWORD}"

mkdir -p /var/run/sshd
printf 'root:%s\n' "$DEMO_SSH_PASSWORD" | chpasswd
# Demo-only: this disposable target exists solely to exercise the SSH channel.
# Ubuntu's default root login is prohibit-password, which would reject the
# demo credential even though it is correct.
sed -i 's/^#\?PermitRootLogin.*/PermitRootLogin yes/' /etc/ssh/sshd_config
sed -i 's/^#\?PasswordAuthentication.*/PasswordAuthentication yes/' /etc/ssh/sshd_config

printf '[client]\nuser=root\npassword=%s\nhost=db\n' "$DEMO_DB_ROOT_PASSWORD" > /root/.my.cnf
chmod 0600 /root/.my.cnf

# depends_on is not a substitute for an application-level connection retry:
# even a healthy container can be restarted or briefly lose its TCP listener.
db_ready=0
for _ in $(seq 1 60); do
  if mysql --defaults-file=/root/.my.cnf --connect-timeout=2 -e 'SELECT 1' >/dev/null 2>&1; then
    db_ready=1
    break
  fi
  sleep 2
done
if [ "$db_ready" -ne 1 ]; then
  echo "MySQL did not accept TCP connections within 120 seconds" >&2
  exit 1
fi
mysql --defaults-file=/root/.my.cnf demo < /demo-seed/seed.sql

exec /usr/sbin/sshd -D -e

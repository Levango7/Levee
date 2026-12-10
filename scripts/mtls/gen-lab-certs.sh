#!/usr/bin/env sh
# 仅用于隔离实验室：生成一张自签名 CA、LEVEE 服务端证书与一张
# OpsMesh intake 客户端证书。生产证书必须由组织 PKI 按
# docs/runbooks/mtls-certificate-issuance-rotation.md 签发。
#
# 用法: gen-lab-certs.sh <trust-domain> <tenant-id> [out-dir]
# 默认 out-dir=./lab-mtls；目录必须不存在或为空，绝不覆盖既有私钥。

set -eu
umask 077

# Git Bash rewrites /CN=... arguments into Windows paths unless this is set.
# Harmless on Linux/macOS where the variable is not used by OpenSSL.
export MSYS_NO_PATHCONV=1

die() {
	printf 'error: %s\n' "$*" >&2
	exit 1
}

[ "$#" -ge 2 ] || die "usage: $0 <trust-domain> <tenant-id> [out-dir]"

TRUST_DOMAIN=$1
TENANT=$2
OUT=${3:-./lab-mtls}

printf '%s' "$TRUST_DOMAIN" | grep -Eq '^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$' \
	|| die "trust domain must be lowercase DNS-ish text: $TRUST_DOMAIN"
printf '%s' "$TENANT" | grep -Eq '^[a-z0-9][a-z0-9-]{1,62}[a-z0-9]$' \
	|| die "tenant id must match the tenant registry grammar: $TENANT"
command -v openssl >/dev/null 2>&1 || die "openssl not found"

if [ -d "$OUT" ] && [ -n "$(ls -A "$OUT" 2>/dev/null)" ]; then
	die "output directory is not empty: $OUT"
fi
mkdir -p "$OUT"
cd "$OUT"

cat >ca.ext <<'EOF'
basicConstraints=critical,CA:TRUE
keyUsage=critical,keyCertSign,cRLSign
subjectKeyIdentifier=hash
EOF

cat >server.ext <<'EOF'
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth
subjectAltName=DNS:localhost,IP:127.0.0.1
EOF

{
	printf 'basicConstraints=critical,CA:FALSE\n'
	printf 'keyUsage=critical,digitalSignature\n'
	printf 'extendedKeyUsage=clientAuth\n'
	printf 'subjectAltName=URI:spiffe://%s/tenant/%s/service/opsmesh\n' "$TRUST_DOMAIN" "$TENANT"
} >client.ext

# CA
openssl req -x509 -newkey rsa:3072 -nodes -days 30 -sha256 \
	-keyout ca.key -out ca.pem \
	-subj "/CN=LEVEE lab client CA" \
	-addext "basicConstraints=critical,CA:TRUE" \
	-addext "keyUsage=critical,keyCertSign,cRLSign" \
	-addext "subjectKeyIdentifier=hash" >/dev/null 2>&1

# LEVEE server certificate
openssl req -new -newkey rsa:3072 -nodes -sha256 \
	-keyout server.key -out server.csr \
	-subj "/CN=levee-lab" >/dev/null 2>&1
openssl x509 -req -in server.csr -CA ca.pem -CAkey ca.key -CAcreateserial \
	-out server.pem -days 30 -sha256 -extfile server.ext >/dev/null 2>&1

# OpsMesh client certificate
openssl req -new -newkey rsa:3072 -nodes -sha256 \
	-keyout client.key -out client.csr \
	-subj "/CN=opsmesh-${TENANT}" >/dev/null 2>&1
openssl x509 -req -in client.csr -CA ca.pem -CAkey ca.key -CAcreateserial \
	-out client.pem -days 30 -sha256 -extfile client.ext >/dev/null 2>&1

rm -f server.csr client.csr ca.srl
chmod 600 ca.key server.key client.key
chmod 644 ca.pem server.pem client.pem

printf 'generated lab certificates in %s\n' "$(pwd)"
printf '  LEVEE:   --tls-cert server.pem --tls-key server.key --http-client-ca ca.pem --http-client-trust-domain %s\n' "$TRUST_DOMAIN"
printf '  OpsMesh: --aiops-levee-tls-cert client.pem --aiops-levee-tls-key client.key --aiops-levee-tls-ca ca.pem\n'
printf '  client SAN: spiffe://%s/tenant/%s/service/opsmesh\n' "$TRUST_DOMAIN" "$TENANT"
printf 'verify: openssl x509 -in client.pem -noout -text | grep -A2 "Subject Alternative Name"\n'

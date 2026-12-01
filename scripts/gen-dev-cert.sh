#!/bin/bash
# Creates a private CA and a server certificate for cipd-meta-service, for
# tests or a small internal setup. For production use a certificate from your
# organization's CA instead.
#
#   scripts/gen-dev-cert.sh <output dir> <host or IP> [<host or IP> ...]
#
# Writes ca.pem (give it to the clients), server.pem and server.key (give them
# to the service as -tls-cert and -tls-key) and ca.key (the CA's private key:
# keep it offline, it is not needed by the service).
set -euo pipefail

if [ $# -lt 2 ]; then
  sed -n '2,10p' "$0" | sed 's/^# \{0,1\}//'
  exit 2
fi
OUT="$1"
shift
FIRST="$1"

SAN=""
for h in "$@"; do
  if [[ "$h" =~ ^[0-9.]+$ || "$h" == *:* ]]; then
    SAN+="IP:$h,"
  else
    SAN+="DNS:$h,"
  fi
done
SAN="${SAN%,}"

mkdir -p "$OUT"
cd "$OUT"
umask 077

openssl ecparam -name prime256v1 -genkey -noout -out ca.key
openssl req -x509 -new -key ca.key -sha256 -days 3650 \
  -subj "/CN=cipd-meta-service dev CA" \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,keyCertSign,cRLSign" \
  -out ca.pem

openssl ecparam -name prime256v1 -genkey -noout -out server.key
openssl req -new -key server.key -subj "/CN=$FIRST" -out server.csr
printf 'subjectAltName=%s\nbasicConstraints=CA:FALSE\nkeyUsage=digitalSignature\nextendedKeyUsage=serverAuth\n' "$SAN" > server.ext
openssl x509 -req -in server.csr -CA ca.pem -CAkey ca.key -CAcreateserial \
  -days 397 -sha256 -extfile server.ext -out server.pem

rm -f server.csr server.ext ca.srl
chmod 644 ca.pem server.pem
chmod 600 ca.key server.key

echo "Created in $OUT:"
echo "  ca.pem      trust this on every client"
echo "  server.pem  -tls-cert (valid 397 days; names: $SAN)"
echo "  server.key  -tls-key"
echo "  ca.key      keep offline"

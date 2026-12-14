#!/bin/bash
# Tries cipd-meta-service under Google's own host names on THIS machine, with an
# unchanged depot_tools: the names resolve to the service, and a private CA
# that is limited to exactly those names makes the certificate trusted.
#
#   try-google-names.sh certs <dir>              make the CA and the certificate
#   try-google-names.sh up   <dir> <service>     hosts entries, trust, service on :443
#   try-google-names.sh down <dir>               undo all of it
#
# <service> is the cipd-meta-service binary. "up" and "down" use sudo, and "up"
# runs the service with the options in SERVICE_ARGS (default: -root ~/cipd-store
# and a -public-url that is one of the names, so that the file links the service
# hands out match the certificate).
# It is for trying things out. On build machines the same three pieces (DNS,
# the CA, the certificate) are set up once in the image instead.
set -euo pipefail

NAMES=(
  chrome-infra-packages.appspot.com
  storage.googleapis.com
  www.googleapis.com
  commondatastorage.googleapis.com
)
MARK_BEGIN="# cipd-meta-service try-google-names begin"
MARK_END="# cipd-meta-service try-google-names end"

cmd="${1:-}"; dir="${2:-}"
[ -n "$cmd" ] && [ -n "$dir" ] || { sed -n '2,13p' "$0" | sed 's/^# \{0,1\}//'; exit 2; }
mkdir -p "$dir"; dir="$(cd "$dir" && pwd)"

make_certs() {
  local constraints="" san="" n
  for n in "${NAMES[@]}"; do
    constraints+="permitted;DNS:$n,"
    san+="DNS:$n,"
  done
  constraints="${constraints%,}"; san="${san%,}"
  (
    cd "$dir"; umask 077
    openssl ecparam -name prime256v1 -genkey -noout -out ca.key
    # The CA may only vouch for these names: a stolen ca.key cannot be used to
    # impersonate anything else.
    openssl req -x509 -new -key ca.key -sha256 -days 825 \
      -subj "/CN=cipd-meta-service Google names CA" \
      -addext "basicConstraints=critical,CA:TRUE,pathlen:0" \
      -addext "keyUsage=critical,keyCertSign,cRLSign" \
      -addext "nameConstraints=critical,$constraints" \
      -out ca.pem
    openssl ecparam -name prime256v1 -genkey -noout -out server.key
    openssl req -new -key server.key -subj "/CN=${NAMES[0]}" -out server.csr
    printf 'subjectAltName=%s\nbasicConstraints=CA:FALSE\nkeyUsage=digitalSignature\nextendedKeyUsage=serverAuth\n' "$san" > server.ext
    openssl x509 -req -in server.csr -CA ca.pem -CAkey ca.key -CAcreateserial \
      -days 397 -sha256 -extfile server.ext -out server.pem
    rm -f server.csr server.ext ca.srl
    chmod 644 ca.pem server.pem; chmod 600 ca.key server.key
  )
  echo "Created ca.pem, server.pem and server.key in $dir"
  echo "ca.key can only sign for: ${NAMES[*]}"
}

case "$cmd" in
  certs)
    make_certs
    ;;
  up)
    service="${3:?usage: try-google-names.sh up <dir> <service binary>}"
    [ -f "$dir/server.pem" ] || make_certs
    # Names -> this machine. The IPv6 lines keep tools from asking DNS for an
    # IPv6 address of the real Google; they get "connection refused" on ::1
    # at once and use 127.0.0.1.
    if ! grep -q "$MARK_BEGIN" /etc/hosts; then
      { echo "$MARK_BEGIN"; for n in "${NAMES[@]}"; do echo "127.0.0.1 $n"; echo "::1 $n"; done; echo "$MARK_END"; } | sudo tee -a /etc/hosts >/dev/null
    fi
    # Trust the CA (macOS here; on Linux put ca.pem into the system store).
    if [ "$(uname -s)" = "Darwin" ]; then
      sudo security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain "$dir/ca.pem"
    else
      echo "Add $dir/ca.pem to the system trust store (update-ca-certificates / update-ca-trust)."
    fi
    # gsutil does not use the system store: give it the CA through its config.
    printf '[Boto]\nca_certificates_file = %s\nhttps_validate_certificates = True\n' "$dir/ca.pem" > "$dir/boto.cfg"
    # Python tools: Homebrew's Python does not read the macOS keychain.
    echo "Start a new shell with:"
    echo "  export BOTO_CONFIG=$dir/boto.cfg SSL_CERT_FILE=$dir/ca.pem DEPOT_TOOLS_UPDATE=0"
    # shellcheck disable=SC2086
    sudo "$service" -addr 127.0.0.1:443 -tls-cert "$dir/server.pem" -tls-key "$dir/server.key" ${SERVICE_ARGS:--root $HOME/cipd-store -public-url https://${NAMES[0]}} >"$dir/service.log" 2>&1 &
    sleep 1
    echo "Service log: $dir/service.log"
    ;;
  down)
    sudo pkill -f "tls-cert $dir/server.pem" || true
    sudo sed -i.bak "/$MARK_BEGIN/,/$MARK_END/d" /etc/hosts && sudo rm -f /etc/hosts.bak
    if [ "$(uname -s)" = "Darwin" ] && [ -f "$dir/ca.pem" ]; then
      sudo security remove-trusted-cert -d "$dir/ca.pem" || true
    fi
    echo "Undone. Unset BOTO_CONFIG and SSL_CERT_FILE in your shell."
    ;;
  *)
    echo "unknown command $cmd" >&2; exit 2 ;;
esac

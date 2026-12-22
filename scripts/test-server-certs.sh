#!/usr/bin/env bash
# exercise initial generation and server-only renewal in an isolated directory
set -euo pipefail
script="$(cd "$(dirname "$0")" && pwd)/make-certs.sh"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"
bash "$script" localhost >/dev/null
if openssl x509 -in certs/server.crt -noout -checkend $((825 * 86400)) >/dev/null; then
    echo "server certificate exceeds the iOS lifetime limit" >&2
    exit 1
fi
before=$(shasum -a 256 certs/{ca,client}.{key,crt} certs/server.key)
original=$(openssl x509 -in certs/server.crt -noout -serial)
bash "$script" localhost --renew-server >/dev/null
[[ $(openssl x509 -in certs/server.crt -noout -serial) != "$original" ]]
[[ $(shasum -a 256 certs/{ca,client}.{key,crt} certs/server.key) == "$before" ]]
openssl verify -purpose sslserver -CAfile certs/ca.crt certs/server.crt

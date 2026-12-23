#!/usr/bin/env bash
# create one password-protected identity for a phone using the existing CA.
set -euo pipefail
umask 077
if [[ ( $# != 2 && $# != 3 ) || $1 != https://* || ! $2 =~ ^[a-zA-Z0-9_-]+$ ]]; then
    echo "usage: $0 https://seed.example.org:18443 device-name [paired-device-id]" >&2
    exit 1
fi
ca=${CERTS_DIR:-certs}
dest="$ca/$2.seedctl"
if [[ ! -f $ca/ca.crt || ! -f $ca/ca.key || ( $# == 2 && -e $dest ) ]]; then
    echo "check the CA files and choose an unused device name" >&2
    exit 1
fi
work=$(mktemp -d)
trap 'rm -f "$work"/device.{key,csr,ext,crt,p12} "$work/ca.der" "$work/password" "$work/seed-pairing.json"; rmdir "$work"' EXIT
openssl ecparam -genkey -name prime256v1 -noout -out "$work/device.key"
openssl req -new -key "$work/device.key" -subj "/CN=ios-$2" -out "$work/device.csr"
printf '%s\n' 'basicConstraints=critical,CA:FALSE' 'keyUsage=critical,digitalSignature' \
    'extendedKeyUsage=clientAuth' > "$work/device.ext"
openssl x509 -req -in "$work/device.csr" -CA "$ca/ca.crt" -CAkey "$ca/ca.key" \
    -set_serial "0x$(openssl rand -hex 16)" -days 365 -sha256 -extfile "$work/device.ext" -out "$work/device.crt"
openssl x509 -in "$ca/ca.crt" -outform DER -out "$work/ca.der"
if [[ $# == 3 ]]; then
    openssl rand -hex 32 > "$work/password"
    set -- "$1" "$2" "$3" -passout "file:$work/password"
else
    echo 'choose a strong, unique export password for the phone'
fi
openssl pkcs12 -export -in "$work/device.crt" -inkey "$work/device.key" \
    -keypbe PBE-SHA1-3DES -certpbe PBE-SHA1-3DES -macalg sha1 -out "$work/device.p12" "${@:4}"
if [[ $# -ge 3 ]]; then
    jq -n --arg server "$1" --arg ca "$(openssl base64 -A -in "$work/ca.der")" \
        --arg identity "$(openssl base64 -A -in "$work/device.p12")" --rawfile password "$work/password" \
        '{profile:{server:$server,ca:$ca,identity:$identity},password:($password|rtrimstr("\n"))}' > "$work/seed-pairing.json"
    app=com.atomicstack.SeedRemote
    xcrun devicectl device copy to --device "$3" --domain-type appDataContainer --domain-identifier "$app" \
        --source "$work/seed-pairing.json" --destination Library/Caches/seed-pairing.json --timeout 45
    xcrun devicectl device process launch --device "$3" --terminate-existing "$app"
    exit 0
fi
set -C
jq -n --arg server "$1" --arg ca "$(openssl base64 -A -in "$work/ca.der")" \
    --arg identity "$(openssl base64 -A -in "$work/device.p12")" \
    '{server: $server, ca: $ca, identity: $identity}' > "$dest"
echo "transfer $dest privately and delete the file after pairing"

#!/bin/sh
set -eu

if [ "$#" -ne 1 ]; then
    printf 'Usage: %s NEW_DIRECTORY\n' "$0" >&2
    exit 2
fi

umask 077
mkdir -- "$1"
cd -- "$1"
mkdir www

openssl req -x509 -newkey rsa:2048 -nodes -days 45 -sha256 \
    -subj '/CN=VM NS3 Lab test CA' \
    -addext 'basicConstraints=critical,CA:TRUE,pathlen:0' \
    -addext 'keyUsage=critical,keyCertSign,cRLSign' \
    -keyout CA.key -out CA.pem
openssl req -new -newkey rsa:2048 -nodes -subj '/CN=lab.test' \
    -keyout server.key -out server.csr
cat >server.ext <<'EOF'
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth
subjectAltName=DNS:lab.test
EOF
openssl x509 -req -in server.csr -CA CA.pem -CAkey CA.key -CAcreateserial \
    -days 45 -sha256 -extfile server.ext -out server.pem
openssl verify -CAfile CA.pem -purpose sslserver -verify_hostname lab.test server.pem

dd if=/dev/urandom of=www/payload.bin bs=1048576 count=10 iflag=fullblock status=none
sha256sum www/payload.bin >payload.sha256
test "$(wc -c <www/payload.bin)" -eq 10485760

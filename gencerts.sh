#!/bin/sh
# Makes the certificates that the parser and the server use to recognize each other.
# usage: gencerts.sh <server host name> <new directory for the output>
#
# The server needs server.crt, server.key and client.crt.
# The parser needs client.crt, client.key and server.crt.
# Keep the .key files private and out of git.
set -eu
umask 077
host=$1
dir=$2
mkdir -p "$dir"

for name in server client; do
    if [ -e "$dir/$name.key" ]; then
        echo "$dir/$name.key already exists" >&2
        exit 1
    fi
done

make_cert() { # name, common name, usage
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 3650 \
        -subj "/CN=$2" -addext "subjectAltName=DNS:$2" -addext "extendedKeyUsage=$3" \
        -addext "basicConstraints=critical,CA:FALSE" \
        -keyout "$dir/$1.key" -out "$dir/$1.crt" 2>/dev/null
}
make_cert server "$host" serverAuth
make_cert client miniroute-parser clientAuth

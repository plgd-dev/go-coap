#!/bin/sh
# Builds the uoscore-uedhoc peer as net/edhoc/testdata/interop/.build/uoscore/peer.
set -eu

REPO=https://github.com/eriptic/uoscore-uedhoc.git
COMMIT=4e96e1a09ea1759be18aee546ef728d67b2c48df # v3.2.0

here=$(cd "$(dirname "$0")" && pwd)
out="$here/../.build/uoscore"
src="$out/src"

if [ ! -d "$src/.git" ]; then
	mkdir -p "$src"
	git -C "$src" init -q
	git -C "$src" remote add origin "$REPO"
fi
git -C "$src" fetch -q --depth 1 origin "$COMMIT"
git -C "$src" checkout -q "$COMMIT"
git -C "$src" submodule update -q --init --depth 1 \
	externals/zcbor externals/tinycrypt externals/compact25519

ext="$src/externals"
# crypto_p256.c is only used with mbedTLS.
set --
for f in "$src"/src/common/*.c; do
	case $f in */crypto_p256.c) ;; *) set -- "$@" "$f" ;; esac
done
${CC:-cc} -std=c11 -O1 -w \
	-DZCBOR -DZCBOR_CANONICAL -DTINYCRYPT -DCOMPACT25519 -DMESSAGE_4 \
	-DEAD_SIZE=0 -DC_I_SIZE=1 -DC_R_SIZE=1 -DSUITES_I_SIZE=2 \
	-DID_CRED_I_SIZE=296 -DID_CRED_R_SIZE=296 -DCRED_I_SIZE=293 -DCRED_R_SIZE=293 \
	-DOSCORE_MAX_PLAINTEXT_LEN=1024 -DE_OPTIONS_BUFF_MAX_LEN=100 -DI_OPTIONS_BUFF_MAX_LEN=100 \
	-I"$src/inc" -I"$ext/tinycrypt/lib/include" -I"$ext/zcbor/include" \
	-I"$ext/compact25519/src" -I"$ext/compact25519/src/c25519" \
	"$src"/src/edhoc/*.c "$@" "$src"/src/cbor/*.c \
	"$ext"/tinycrypt/lib/source/*.c \
	"$ext"/compact25519/src/*.c "$ext"/compact25519/src/c25519/*.c \
	"$ext"/zcbor/src/zcbor_common.c "$ext"/zcbor/src/zcbor_decode.c "$ext"/zcbor/src/zcbor_encode.c \
	"$here/peer.c" -o "$out/peer"
echo "$out/peer"

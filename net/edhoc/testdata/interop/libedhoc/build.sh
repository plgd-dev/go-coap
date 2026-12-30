#!/bin/sh
# Builds the libedhoc peer as net/edhoc/testdata/interop/.build/libedhoc/peer.
set -eu

REPO=https://github.com/kamil-kielbasa/libedhoc.git
COMMIT=0363bd3af02265e919e888b60ccffb4606b68f16 # v2.3.3

here=$(cd "$(dirname "$0")" && pwd)
out="$here/../.build/libedhoc"
src="$out/src"

if [ ! -d "$src/.git" ]; then
	git clone -q "$REPO" "$src"
fi
git -C "$src" fetch -q origin
git -C "$src" checkout -q "$COMMIT"
git -C "$src" submodule update -q --init --depth 1 externals/zcbor externals/Unity externals/compact25519
git -C "$src" submodule update -q --init --recursive --depth 1 externals/mbedtls

# mbedTLS generates part of its source with Python scripts. The venv is
# rebuilt when requirements.txt changes or an earlier install failed.
stamp="$out/venv/requirements.txt"
if ! cmp -s "$here/requirements.txt" "$stamp"; then
	rm -rf "$out/venv"
	python3 -m venv "$out/venv"
	"$out/venv/bin/pip" install -q --require-hashes --only-binary=:all: -r "$here/requirements.txt"
	cp "$here/requirements.txt" "$stamp"
fi

cmake -S "$here" -B "$out/build" -G Ninja -DCMAKE_BUILD_TYPE=Release \
	-DLIBEDHOC_SRC="$src" -DPython3_EXECUTABLE="$out/venv/bin/python" \
	-Wno-dev -Wno-deprecated >/dev/null
cmake --build "$out/build" --target peer >/dev/null
cp "$out/build/peer" "$out/peer"
echo "$out/peer"

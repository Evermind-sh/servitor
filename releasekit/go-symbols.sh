#!/bin/sh
# Reproduce the pinned updater and upload only a matching debugging companion.
set -eu
binary=$(realpath "$1")
mkdir -p "$2"
out=$(cd "$2" && pwd)
tag=${3:?upstream tag}
src=${4:?updater checkout}
target=${5:?Sentry org/project}
image=${6:?Docker image with objcopy and cmp}
arch=${7:-arm64}
# Rebuild the exact runtime tag even if the host toolkit has moved ahead.
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
git -C "$src" archive "refs/tags/$tag" >"$tmp/src.tar"
tar -xf "$tmp/src.tar" -C "$tmp"
(
 cd "$tmp"
 export CGO_ENABLED=0 GOOS=linux GOARCH="$arch"
 go build -trimpath -buildvcs=false -ldflags "-s -w -buildid= -X main.version=$tag" -o "$out/control" ./cmd/device-update
 go build -trimpath -buildvcs=false -ldflags "-buildid= -X main.version=$tag" -o "$out/device-update.debug" ./cmd/device-update
)
cmp "$out/control" "$binary"
docker run --rm --network none --platform "linux/$arch" -v "$out:/symbols:ro" "$image" sh -ec '
 objcopy --dump-section .text=/tmp/release /symbols/control /tmp/control
 objcopy --dump-section .text=/tmp/debug /symbols/device-update.debug /tmp/companion
 cmp /tmp/release /tmp/debug
'
rm "$out/control"
# The stripped Go executable has no GNU build ID. Verify Sentry's derived debug ID too.
sentry debug-file check "$binary" --json >"$out/shipped.json" || test -s "$out/shipped.json"
sentry debug-file check "$out/device-update.debug" --json >"$out/companion.json"
python3 - "$out" <<'PY'
import json, sys
from pathlib import Path
def identity(name):
    return json.loads((Path(sys.argv[1]) / name).read_text())["objects"][0]["debugId"]
if not identity("shipped.json") or identity("shipped.json") != identity("companion.json"):
    raise SystemExit("Go debug ID mismatch")
PY
[ "$target" = - ] || sentry debug-file upload "$target" "$out/device-update.debug" --wait

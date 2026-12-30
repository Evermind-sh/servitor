#!/bin/sh
# Read a product pin.json and check the GitHub binaries or DEVICE_UPDATER_DIST.
set -eu
pin=${1:?pin.json}
out=${2:?output directory}
target=${3:?device platform}
shift 3
# field KEY [SUBKEY]: one string from pin.json.
field() { python3 -I -c 'import json,sys; v=json.load(open(sys.argv[1])); [v := v[k] for k in sys.argv[2:]]; print(v)' "$pin" "$@"; }
repo=$(field repo)
tag=$(field tag)
if [ $# -eq 0 ]; then
  host="$(uname -s | tr A-Z a-z)-$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')"
  set -- "$target"
  [ "$host" = "$target" ] || set -- "$target" "$host"
fi
mkdir -p "$out"
for platform in "$@"; do
  want=$(field assets "$platform")
  name="device-update-$platform"
  file="$out/$name"
  have=$( [ -f "$file" ] && shasum -a 256 "$file" | cut -d' ' -f1 || true)
  if [ "$have" != "$want" ]; then
    tmp=$(mktemp -d)
    if [ -n "${DEVICE_UPDATER_DIST:-}" ]; then
      cp "$DEVICE_UPDATER_DIST/$name" "$tmp/$name"
    else
      gh release download "$tag" --repo "$repo" --pattern "$name" --dir "$tmp"
    fi
    have=$(shasum -a 256 "$tmp/$name" | cut -d' ' -f1)
    if [ "$have" != "$want" ]; then
      rm -rf "$tmp"
      echo "fetch: $name from $repo $tag has sha256 $have, pin.json says $want" >&2
      exit 1
    fi
    install -m 0755 "$tmp/$name" "$file"
    rm -rf "$tmp"
  fi
done
printf '%s %s %s\n' "$repo" "$tag" "$(field assets "$target")" >"$out/updater-version"

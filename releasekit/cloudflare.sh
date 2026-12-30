#!/bin/sh
# Input is the output of artifacts.stage in a fresh temporary directory.
# Callbacks run in the product directory and receive the candidate URL or version.
set -eu
kit=$(cd "$(dirname "$0")" && pwd)
config=${1:?Wrangler JSON config}
origin=${2:?HTTPS origin}
version=${3:?version}
assets=${4:?staged directory}
test_script=${5:?live test script}
promote=${6:-}
wrangler=${WRANGLER:-wrangler}
export CLOUDFLARE_ACCOUNT_ID=$(jq -er .account_id "$config")
case "$origin" in https://*) ;; *) exit 2 ;; esac
work=$(mktemp -d)
token=$(openssl rand -hex 24)
database() {
    "$wrangler" d1 execute DB --config "$config" --remote --yes "$@"
}
cleanup() {
    rm -rf "$work"
    if [ "${preview:-}" = yes ]; then
        database --command "DELETE FROM candidates WHERE token='$token'" >/dev/null
    fi
}
trap cleanup EXIT
curl -fsS "$origin/v1/updates.json" >"$work/current.json"
python3 - "$work/current.json" "$assets/updates.json" "$version" "$config" <<'PY'
import json,sys
from pathlib import Path
current, incoming, version, config = sys.argv[1:]
old = json.loads(Path(current).read_text())["data"]
new = json.loads(Path(incoming).read_text())["data"]
binding = json.loads(Path(config).read_text())["vars"]
for field in ("product","channel","platform"):
    if old[field] != new[field] or new[field] != binding[field.upper()]:
        sys.exit("Feed identity mismatch: " + field)
if new["latest"] != version:
    sys.exit("Wrong version")
if old["latest"] and tuple(map(int, old["latest"].split("."))) >= tuple(map(int, version.split("."))):
    sys.exit("Version must be newer than " + old["latest"])
PY
bucket=$(jq -er '.r2_buckets[] | select(.binding=="BUNDLES") | .bucket_name' "$config")
file=$(jq -er '.data.steps[0].download' "$assets/updates.json")
case "$file" in "$version-full.tar.gz"|"$version-full.zip") ;; *) exit 2 ;; esac
object="$(jq -er .vars.CHANNEL "$config")/$(shasum -a 256 "$assets/$file" | cut -d' ' -f1)/$file"
"$wrangler" r2 object put "$bucket/$object" --remote --file "$assets/$file"
python3 "$kit/catalog.py" "$assets/updates.json" "$object" "$token" >"$work/candidate.sql"
preview=yes
database --command "$(cat "$work/candidate.sql")" >/dev/null
sh "$test_script" "$origin/candidate/$token"
if [ -z "$promote" ]; then
    echo "Candidate verified. Stable feed unchanged."
    exit 0
fi
sh "$promote" "$version" "$assets"
python3 "$kit/catalog.py" "$assets/updates.json" "$object" >"$work/release.sql"
database --command "$(cat "$work/release.sql")"
curl -fsS "$origin/v1/updates.json" | jq -e --arg v "$version" '.data.latest == $v'
curl -fsS "$origin/v1/$file" -o "$work/live"
cmp "$assets/$file" "$work/live"
echo "Verified published release $version"

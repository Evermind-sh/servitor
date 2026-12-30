#!/bin/sh
# Export the exact tagged module into an offline consumer. Run from the upstream repository.
set -eu
tag=${1:?release tag}
dest=${2:?consumer source directory}
rev=$(git rev-parse --verify "refs/tags/$tag^{commit}")
test ! -e "$dest" || { echo "Use a new directory and review its diff before replacing an existing pin." >&2; exit 1; }
mkdir -p "$dest"
set --
if git cat-file -e "$rev:releasekit" 2>/dev/null; then set -- releasekit; fi
git archive "$rev" go.mod update.go update_test.go cmd engine report trustlist "$@" README.md | tar -xf - -C "$dest"
printf 'github.com/Evermind-sh/servitor %s %s\n' "$tag" "$rev" > "$dest/UPSTREAM"

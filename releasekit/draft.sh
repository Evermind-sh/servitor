#!/bin/sh
# Exercise GitHub delivery without publishing a tag.
set -eu
repo=${1:?private repository}
assets=${2:?staged assets}
download=${3:?empty destination}
file=$(jq -er '.data.steps[0].download' "$assets/updates.json")
printf '%s\n' "$file" | grep -Eq '^[0-9]+[.][0-9]+[.][0-9]+-full[.](tar[.]gz|zip)$'
test "$file" = "$(basename "$file")"
test "$(gh repo view "$repo" --json isPrivate --jq .isPrivate)" = true
tag=updater-e2e-$(openssl rand -hex 10)
id=
cleanup() {
    if [ -n "$id" ]; then
        test "$(gh api "repos/$repo/releases/$id" --jq '[.draft,.tag_name]|@tsv')" = "$(printf 'true\t%s' "$tag")" || exit 1
        gh api -X DELETE "repos/$repo/releases/$id"
        echo "Removed test draft $id"
    fi
}
trap cleanup EXIT
trap 'exit 1' INT TERM
echo "Test draft $tag"
id=$(gh api -X POST "repos/$repo/releases" -f tag_name="$tag" -f name="$tag" -F draft=true -F prerelease=true --jq .id)
echo "Created draft $id"
gh release upload "$tag" --repo "$repo" "$assets/$file" "$assets/updates.json" "$assets/SHA256SUMS"
gh release download "$tag" --repo "$repo" --dir "$download"
cmp "$assets/SHA256SUMS" "$download/SHA256SUMS"
(cd "$download" && shasum -a 256 -c SHA256SUMS)
echo "GitHub round trip verified"

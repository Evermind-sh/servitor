#!/bin/sh
# Idempotently confirm the GitHub release matches the staged assets before promotion.
set -eu
repo=${1:?repo}
tag=${2:?tag}
assets=${3:?staged directory}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
file=$(jq -er '.data.steps[0].download' "$assets/updates.json")
gh release view "$tag" --repo "$repo" --json isDraft,isPrerelease,assets |
    jq -e --arg file "$file" '(.isDraft or .isPrerelease | not) and
        ([.assets[].name] | sort) == ([$file,"updates.json","SHA256SUMS"] | sort)'
gh release download "$tag" --repo "$repo" --dir "$work"
cmp "$assets/SHA256SUMS" "$work/SHA256SUMS"
(cd "$work" && shasum -a 256 -c SHA256SUMS)

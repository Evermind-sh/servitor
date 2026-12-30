#!/bin/sh
# Build the release binaries into dist/, and optionally publish them as the GitHub release for the tag:
#   dist/device-update-<os>-<arch>   for linux/arm64, linux/amd64 and darwin/arm64
#   dist/releasekit.tar.gz (optional host tools)
#   dist/SHA256SUMS
# Usage: ./release.sh [VERSION] [--publish]   (default VERSION: `git describe --tags --always --dirty`)
# Products pin a tag and the sha256 of the binary they ship; the toolchain line in go.mod makes every
# machine produce the same bytes, so a product can test against dist/ before the release exists.
set -eu
cd "$(dirname "$0")"
publish=
version=
for arg in "$@"; do
  case $arg in
    --publish) publish=1 ;;
    *) version=$arg ;;
  esac
done
version=${version:-$(git describe --tags --always --dirty)}
if [ -n "$publish" ]; then
  [ -z "$(git status --porcelain)" ] || { echo "release: the tree has uncommitted changes" >&2; exit 1; }
  [ "$(git rev-parse "$version^{commit}")" = "$(git rev-parse HEAD)" ] || { echo "release: HEAD is not tag $version" >&2; exit 1; }
  git ls-remote --exit-code --tags origin "refs/tags/$version" >/dev/null || { echo "release: push tag $version first" >&2; exit 1; }
  go vet ./...
  go test -race ./...
fi
rm -rf dist
mkdir -p dist
for target in linux/arm64 linux/amd64 darwin/arm64; do
  os=${target%/*}
  arch=${target#*/}
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -buildvcs=false \
    -ldflags "-s -w -buildid= -X main.version=$version" \
    -o "dist/device-update-$os-$arch" ./cmd/device-update
done
COPYFILE_DISABLE=1 tar -czf dist/releasekit.tar.gz releasekit/*.py releasekit/*.mjs releasekit/*.sh releasekit/*.sql
(cd dist && shasum -a 256 device-update-* releasekit.tar.gz > SHA256SUMS)
cat dist/SHA256SUMS
if [ -n "$publish" ]; then
  gh release create "$version" --verify-tag --title "$version" \
    --notes "Built locally with $(go version | cut -d' ' -f3). Verify with: shasum -a 256 -c SHA256SUMS" \
    dist/device-update-* dist/releasekit.tar.gz dist/SHA256SUMS
fi

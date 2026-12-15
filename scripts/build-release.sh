#!/usr/bin/env bash
# Linux runner, one native architecture per job. Reuse the actual server
# executable from the tested Docker image in the Linux archive.
set -euo pipefail
version=${1:?usage: build-release.sh VERSION OUTPUT_DIR}
out=${2:?missing output directory}
arch=$(go env GOHOSTARCH)
revision=$(git rev-parse HEAD)
[[ $(go env GOHOSTOS) == linux && ($arch == amd64 || $arch == arm64) ]]
[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+(-ci-[0-9a-f]{12})?$ ]]
mkdir -p "$out"
work=$(mktemp -d)
container=
cleanup() {
  if [[ -n $container ]]; then docker rm -v "$container" >/dev/null; fi
  rm -r "$work"
}
trap cleanup EXIT
image="akashi-release:$version-$arch"
# Override the Dockerfile's local UI build stage with the same browser-tested
# files that the Darwin build embeds. Keep the normal Dockerfile self-contained.
mkdir -p "$work/frontend/ui"
cp -R ui/dist "$work/frontend/ui/"
docker build --build-context "ui-builder=$work/frontend" --pull --load --provenance=false --build-arg "VERSION=$version" \
  --label "org.opencontainers.image.source=https://github.com/ashita-ai/akashi" \
  --label "org.opencontainers.image.revision=$revision" \
  --label "org.opencontainers.image.version=$version" -t "$image" .
python3 scripts/smoke_release.py --image "$image" --version "$version" --frontend ui/dist
container=$(docker create "$image")
docker cp "$container:/usr/local/bin/akashi" "$work/akashi"
cp LICENSE "$work/"
export CGO_ENABLED=0
for os in linux darwin; do
  if [[ $os == darwin ]]; then
    GOOS=darwin go build -tags ui -trimpath -ldflags="-s -w -X main.version=$version" -o "$work/akashi" ./cmd/akashi
  fi
  GOOS="$os" go build -tags lite -trimpath -ldflags="-s -w -X main.version=$version" -o "$work/akashi-local" ./cmd/akashi-local
  printf 'version=%s\nrevision=%s\nos=%s\narch=%s\n' "$version" "$revision" "$os" "$arch" > "$work/BUILDINFO"
  for bin in akashi akashi-local; do
    govulncheck -mode=binary "$work/$bin"
    tar -C "$work" -czf "$out/$bin-$version-$os-$arch.tar.gz" "$bin" LICENSE BUILDINFO
  done
done
# Verify the executable recovered from the archive, including an MCP restart.
tar -C "$work" -xzf "$out/akashi-local-$version-linux-$arch.tar.gz"
python3 scripts/smoke_release.py --lite "$work/akashi-local" --version "$version"
verify=(python3 scripts/verify_release.py "$out" "$version" "$revision" --part "$arch")
if [[ ${GITHUB_EVENT_NAME:-} == push && ${GITHUB_REF:-} == refs/tags/* ]]; then
  verify+=(--images)
  docker save "$image" | gzip -1 > "$out/image-$arch.tar.gz"
fi
(cd "$out" && sha256sum ./*.tar.gz > "checksums-$arch.txt")
"${verify[@]}"

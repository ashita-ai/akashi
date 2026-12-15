#!/usr/bin/env bash
# Invoked only in the privileged release job after all CI checks succeed.
# CI builds the candidate images once. Never rebuild with registry credentials.
set -euo pipefail
version=$(bash scripts/release-version.sh)
tag="v$version"
[[ $GITHUB_EVENT_NAME == push && $GITHUB_REF == "refs/tags/$tag" && $GITHUB_REPOSITORY == ashita-ai/akashi ]]
out=${1:?missing artifact directory}
# Check every file before involving the Docker daemon or the GitHub API. Only
# verified public checksums and names may enter the release asset list.
checksums=$(python3 scripts/verify_release.py "$out" "$version" "$GITHUB_SHA" --images)
cd "$out"
registry=ghcr.io/ashita-ai/akashi
assets=()
while read -r _ name; do assets+=("$name"); done <<< "$checksums"
[[ ! -L SHA256SUMS ]]
printf '%s\n' "$checksums" > SHA256SUMS
for arch in amd64 arm64; do docker load --input "image-$arch.tar.gz"; done
for arch in amd64 arm64; do
  local_image="akashi-release:$version-$arch"
  metadata=$(docker image inspect -f '{{.Os}}/{{.Architecture}} {{index .Config.Labels "org.opencontainers.image.version"}} {{index .Config.Labels "org.opencontainers.image.revision"}}' "$local_image")
  if [[ $metadata != "linux/$arch $version $GITHUB_SHA" ]]; then
    echo "Image metadata mismatch for $local_image" >&2
    exit 1
  fi
  docker tag "$local_image" "$registry:$version-$arch"
done
# Treat lookup failures as a stop condition too. A failed "release view"
# cannot distinguish a missing release from a transient GitHub API outage.
releases=$(gh api --paginate "repos/$GITHUB_REPOSITORY/releases" --jq '.[].tag_name')
if grep -Fxq "$tag" <<< "$releases"; then
  echo "Release $tag already exists" >&2
  exit 1
fi
remote_sha=$(gh api "repos/$GITHUB_REPOSITORY/commits/refs/tags/$tag" --jq .sha)
if [[ $remote_sha != "$GITHUB_SHA" ]]; then
  echo "Release tag changed during CI" >&2
  exit 1
fi
printf '%s' "$GH_TOKEN" | docker login ghcr.io -u "$GITHUB_ACTOR" --password-stdin
trap 'docker logout ghcr.io >/dev/null' EXIT
for arch in amd64 arm64; do docker push "$registry:$version-$arch"; done
docker buildx imagetools create --tag "$registry:$version" "$registry:$version-amd64" "$registry:$version-arm64"
docker buildx imagetools inspect "$registry:$version"
gh release create "$tag" --repo "$GITHUB_REPOSITORY" --verify-tag --generate-notes \
  --title "Akashi $tag" --notes "Pull $registry:$version on linux/amd64 or linux/arm64." \
  SHA256SUMS "${assets[@]}"

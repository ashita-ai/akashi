#!/usr/bin/env bash
# A release tag must point at a reviewed commit already in main's history.
# Other events always produce a unique, non-publishable development version.
set -euo pipefail
if [[ ${GITHUB_EVENT_NAME:?} == push && ${GITHUB_REF:?} == refs/tags/* ]]; then
  tag=${GITHUB_REF#refs/tags/}
  if ! [[ $tag =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
    echo "Expected a stable vMAJOR.MINOR.PATCH tag" >&2
    exit 1
  fi
  if [[ $(git rev-parse HEAD) != "$GITHUB_SHA" || $(git rev-parse "refs/tags/$tag^{commit}") != "$GITHUB_SHA" ]] ||
      ! git merge-base --is-ancestor "$GITHUB_SHA" refs/remotes/origin/main; then
    echo "Release tag must identify this commit on main" >&2
    exit 1
  fi
  echo "${tag#v}"
else
  echo "0.0.0-ci-${GITHUB_SHA:0:12}"
fi

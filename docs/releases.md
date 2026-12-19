# Building and Releasing Akashi

!!! info "Maintainer guide"
    This page covers how CI builds release candidates, how to verify release checksums and container images offline, and how stable tags are published. If you just want to run Akashi, see [Self-Hosting & Docker](self-hosting.md).

Pull requests, merge queue entries, pushes to main, weekly checks and manual
CI runs build candidates. The weekly check shuffles integration tests. To
reproduce a failure, run `go test -race -count=1 -tags integration -shuffle=SEED ./path/to/package`
with the seed and package from the log.

Only a stable version tag pushed to `ashita-ai/akashi` can publish
a release. GitHub Pages has its own workflow for the public site on main.
Application rollouts, database upgrades and SDK registry publishing stay separate.

## Inspect a candidate

Open **Actions → CI**. After the workflow reaches main you can also run it manually.

```sh
gh workflow run ci.yml --ref main
gh run list --workflow ci.yml --limit 5
```

Use the successful run's ID as `RUN_ID` and check out the exact commit tested
by CI. Pull requests may test a merge commit. The three release artifacts
are available for seven days. Download them into a fresh directory.

```sh
REVISION=$(git rev-parse HEAD)
VERSION="0.0.0-ci-$(printf '%.12s' "$REVISION")"
mkdir candidate
for part in amd64 arm64 chart; do
  gh run download "$RUN_ID" --name "release-$part" --dir candidate
done
python3 scripts/verify_release.py candidate "$VERSION" "$REVISION"
```

The verifier requires exactly one checksum per expected file. It checks
the chart version and app version, and compares each archive's `BUILDINFO`
to the expected revision, version, operating system and architecture.
A successful check prints the nine public checksums. Pick the archive for
your operating system (`linux` or `darwin`) and architecture (`amd64` or `arm64`).
To run Akashi self-contained, use `akashi-local` for MCP over stdio with SQLite.
To run with services, use `akashi` for HTTP and the dashboard with PostgreSQL.
See [self-hosting](self-hosting.md) and the [chart guide](https://github.com/ashita-ai/akashi/blob/main/charts/akashi/README.md).

Each Linux runner boots its own server image against disposable TimescaleDB,
checks migrations, login, UI assets and a conflict review, and exercises the
archived `akashi-local` executable across two restarts. It must resolve both opposing
text instructions and a [settings conflict](conflicts.md#declared-settings-with-sqlite)
from declarations made in separate processes. The Linux server comes from that
image. macOS binaries are cross-compiled. All eight binaries must pass
`govulncheck`. The source audit also blocks on findings in test code. The Go integration
suite requires 75% statement coverage outside command packages.
Dashboard and TypeScript SDK builds also block on high or critical
npm findings, including development tools. The chart checks render
manifests without connecting to a cluster.

## Prepare an approval for the release files

For an optional [action receipt](action-receipts.md), capture the inputs
of a complete stable release from a protected, immutable directory.
Use the tag's version without the leading `v` and the full commit SHA.
Write the operation **outside** the release directory.

```sh
python3 scripts/verify_release.py dist "$VERSION" "$REVISION" --receipt-operation > operation.json
```

Require exit 0. The operation binds the destination repository, tag,
revision, registry tags, nine public assets and both saved image archives.
It requires a complete stable build with images. The nine public checksums
alone omit the images. Regenerate the operation from the actual inputs
before checking the grant. A changed image with a fresh checksum changes
the operation too.

This command runs offline. It neither loads images nor verifies live tags,
registry state, the final multi-platform digest or the actual publication.
Those require separate checks and observations. The standard publish job
continues to use its existing checks and does not require a receipt.

Use the [publication comparison](release-shadow.md) to also pin the
expected public files and images before approval, or to compare a release
with that expectation after the build artifacts expire.

## Publish a stable version

Before the first release, restrict creation and updates of `v*` tags to
release maintainers with repository rulesets. Confirm Actions can write
repository contents and packages in the publish job. If the GHCR package
already exists, grant this repository access. New packages may be private. Before announcing
public downloads, verify an anonymous image pull with a clean Docker config. The job uses the run's GitHub token.

1. Pick a fresh stable tag such as `v1.2.3`. Set `TAG` and `COMMIT` to the
   intended version and the reviewed commit on main. Check that CI passed
   for that commit and review schema upgrades and rollback compatibility.
2. Create and push only that tag when ready to publish.

   ```sh
   git fetch origin main --tags
   git merge-base --is-ancestor "$COMMIT" origin/main &&
     git tag -a "$TAG" "$COMMIT" -m "Akashi $TAG" &&
     git push origin "refs/tags/$TAG"
   ```

3. Watch the **CI** run for the tag. It repeats the gates and checks the saved
   Docker archive checksums alongside the public files. Before logging in to GHCR,
   CI verifies each image's OS, architecture, version and source revision.
   It publishes both Linux architectures to
   `ghcr.io/ashita-ai/akashi` and creates a GitHub release with eight archives,
   the matching Helm chart and `SHA256SUMS`. Image tags omit the initial `v`.
4. Read **Compare public release with tested files (advisory)** and
   download its publication evidence. A green workflow alone cannot
   establish a match. Investigate any differences or unavailable results
   [before announcing downloads](release-shadow.md#interpret-the-result).
5. Verify the release in a clean directory. Record the multi-platform digest
   for deployment.

   ```sh
   gh release download "$TAG" --repo ashita-ai/akashi
   shasum -a 256 -c SHA256SUMS
   docker buildx imagetools inspect "ghcr.io/ashita-ai/akashi:${TAG#v}"
   ```

A failed upload can leave registry images or a draft release. Inspect both
before retrying the failed job with the original artifacts. Publication stops
when a release already exists. Never move a published tag. For corrections,
cut a new version. For a rollback, check the previous image against the
current schema and restore a tested database backup if needed before switching
traffic. Check `/readyz` and a disposable conflict review after rollout.

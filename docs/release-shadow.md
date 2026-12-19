# Verifying Published Release Artifacts

!!! info "Maintainer guide"
    Read-only verification workflow (`scripts/release_shadow.py`) that compares published GitHub Release archives and GHCR container digests against the candidate built by CI. Advisory only—it never blocks, retries, or modifies a release.

Akashi can compare a stable release with the files tested by CI using only Python 3.9+ and the standard library. The [script](https://github.com/ashita-ai/akashi/blob/main/scripts/release_shadow.py) hashes downloaded bytes without installing, extracting to disk, or executing the release.

The CI comparison runs after an attempted publication of a stable Akashi
tag, including a failed publisher job. It downloads the same candidate
artifacts in a separate job with read-only repository access and reads
public destinations anonymously. Its result is advisory. It cannot block,
retry or undo publication.

**CI does not check approval.** It reconstructs the expectation after the
attempt. The code and candidate come from the same workflow. A compromised
build could change both. For independent review, use a trusted copy of the
reader, an independently retained plan and separate control of signing keys.

## Freeze the candidate before approval

Use a complete, immutable release directory from the [release process](releases.md).
Set `VERSION` to the stable version without `v` and `REVISION` to the full
commit SHA. Each output directory must be new and outside `dist`.

```sh
python3 scripts/release_shadow.py plan dist "$VERSION" "$REVISION" --out candidate
```

Require exit 0. Preserve the original files, including their final newlines.

| File | What it binds |
|---|---|
| `operation.json` | The exact output of `verify_release.py --receipt-operation`. Includes both saved Docker archives, all nine release files, revision and destination tags. |
| `expected.json` | Repository, tag, target revision, nine public files, generated `SHA256SUMS`, and the Linux amd64 and arm64 image config digests. |
| `report.json` | Status, timestamps and file hashes for this run. This unsigned report is useful for troubleshooting. |

With [action receipts](action-receipts.md#sign-one-statement), pass
`--operation candidate/operation.json --expected candidate/expected.json`
through planning, signing, verification and review. Keep an independent
record of the plan and policy. Bind the exact destination and required
preconditions in the policy and state snapshot. Include relevant target
generations where available. The script does not determine whether a
destination may be overwritten.

The executor must regenerate the candidate from the actual protected inputs
before checking the grant. Use the verified plan's `operation_sha256` as
`OPERATION_SHA256` to detect a replacement with fresh checksums.

```sh
python3 scripts/release_shadow.py plan dist "$VERSION" "$REVISION" \
  --operation-sha256 "$OPERATION_SHA256" --out current
```

Check the grant with the regenerated files and fresh preconditions.
The executor still owns authorization, single use, locking and recovery.
GitHub and GHCR do not participate in one atomic publication transaction.

## Read the result independently

A separate observer needs only the version to measure the release.

```sh
python3 scripts/release_shadow.py observe "$VERSION" --out reading
```

For a complete reading, use `reading/observed.json` as the
`--observation` in the observer's signed statement. Preserve a differing
reading even if the executor reported success. With the signed trail,
trusted policy and original inputs, use `receipt review --require-applied`
to require both reported success and an exact observation match.
An incomplete reading leaves no `observed.json` to sign.

To check again after candidate retention expires, set `EXPECTED_SHA256`
from the independently verified plan's `expected_observation_sha256`.
The observer compares the pin only after collecting the public files.

```sh
python3 scripts/release_shadow.py observe "$VERSION" \
  --expected-sha256 "$EXPECTED_SHA256" --out later
```

For a field-by-field comparison while the build files are available,
run the same command as CI. A manual audit can add `--operation-sha256`.

```sh
python3 scripts/release_shadow.py audit dist "$VERSION" "$REVISION" --out evidence
```

## Interpret the result

Download `akashi-publication-evidence-<attempt>` from the tag workflow.
CI requests 30 days of retention for evidence and seven for packaged
artifacts. Archive what you need independently. Read the actual publisher
result separately. A previous publication can still match after a failed
retry. The comparison always declares `authorization` as `not_evaluated`.

| Status | Exit | What to do |
|---|---|---|
| `prepared` or `observed` | 0 | One side is ready. No comparison was requested. |
| `matched` | 0 | The complete public reading matches the candidate or supplied expectation at read time. Check the original approval separately. |
| `mismatch` | 1 | Review `differences` and `failures` before announcing or deploying. A missing file has a null observed value. An extra file has a null expected value. |
| `invalid_candidate` | 2 | Recheck the original inputs and pin. Public reads have not started. |
| `unavailable` | 2 | Recheck visibility, rate limits, metadata, tag stability and connectivity. Retry the reader into a new directory. |

An invocation or output error can exit 2 without a report. Missing evidence
is inconclusive. When one service fails, inspect `partial.json` if present.
If a registry push stopped partway, `sources.json` may contain
`unverified_registry_tags`. Each digest identifies a manifest that was
readable. A null means the read failed, which alone cannot establish
absence. A known difference on the other service still counts as a mismatch.
Never retry the **publisher** solely because the reader failed.

## What a match covers

* The observer resolves the Git tag, reads the release by tag, lists
  uploaded assets by release ID and hashes every download. It repeats
  the metadata reads to detect changes during the scan. Release notes,
  generated source archives and tag signatures are outside the comparison.
* It reads the registry index and both platform tags, verifies the manifests
  by digest, downloads the configs and layers, verifies descriptor sizes
  and hashes, and checks the ordered uncompressed layer hashes against
  each config. Recompression can change a registry digest while preserving
  the image. The expected effect pins config bytes and therefore the layer
  identities. It permits recompression and index metadata changes.
* `sources.json` records GitHub IDs and registry digests for investigation.
  These transport details and report timestamps are outside the signed
  observation. Preserve them separately if the exact index digest matters.
  A match cannot establish who published the bytes or whether a tag moved
  away and back between reads.

The reader targets this repository's release layout. It supports Docker
schema 2 and OCI image manifests, gzip layers and raw OCI layers. It limits
metadata to 2 MiB and individual assets, saved image archives and expanded
layers to 128 MiB each. Unsupported formats or incomplete reads cannot
produce a match. Public access is required for both destinations.

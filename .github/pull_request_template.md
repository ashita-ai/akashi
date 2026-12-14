## Summary

<!-- Describe the problem, the change and the observable result. -->

## Verification

- [ ] Ran `make preflight` before committing and both race suites in [AGENTS.md](https://github.com/ashita-ai/akashi/blob/main/AGENTS.md#required-checks) before pushing.
- [ ] Listed relevant tests, results and any gaps below.

<!-- For detector changes, identify the corpus and compare missed conflicts,
false positives and changes when reversing pairs. Keep private data out. -->

## Impact

<!-- Keep applicable items. Mention migration, compatibility and rollout risks. -->

- [ ] Checked tenant isolation, grants and current-state filtering for affected queries.
- [ ] Updated `api/openapi.yaml` and documentation for API changes.
- [ ] Updated `docs/configuration.md`, `docs/runbook.md` and `.env.example` as applicable for configuration changes.

<!-- End with a blockquote as required by AGENTS.md. Choose an original
5-7-5 haiku or an argument about Marvel, DC, Harry Potter, Star Wars,
Star Trek or Tolkien. -->

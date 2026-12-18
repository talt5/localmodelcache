# Releasing vX.Y.Z

`docs/development.md#release` has the steps. These are the details that matter. The maintainer merges the version PR and decides when to publish; ask before each step that others can see (tag, release edit, publish).

1. **Version PR** on `release/vX.Y.Z` from `origin/master`:
   - Set the version in `deps.env`, `charts/_common/common-sections.yaml` and every `Chart.yaml`, and run precommit.
   - Update `## Compatibility` in `README.md` for this release only: the OpenShift, Kubernetes, vLLM, SGLang and other dependency versions it works with, and only what was really tested with it. Check which vLLM and SGLang releases are new. Keep the "Not tested" line current. `TestCompatibilityList` fails until the list names the new version.
   - Commit `chore(release): set the version to vX.Y.Z`, open the PR, and wait for the maintainer to merge it.
2. **Tag the merge commit**, which must be on `master`: `git fetch && git tag vX.Y.Z <merge sha> && git push origin vX.Y.Z`. Watch every workflow of the tag: `gh run list --commit <sha> --json name,status,conclusion`.
3. **Every image the chart names must pull without a login**: the controller, both node agents, the storage initializer and the MCV `-minimal` image, at the release tag and for every platform the README promises. Use `docker manifest inspect` while logged out, or a token-less registry request. A new GHCR package starts private. **Stop on a 404** and tell the maintainer: a release once shipped with a wrong image name.
4. **Verify the bundle** of the draft release: download it to a new, empty folder in the scratchpad, check its `.sha256` and the inner `SHA256SUMS`, and run `python3 -I hack/airgapped/verify.py <folder>`. Check that `UPGRADE.md` has the new section, that the CRDs and charts have the new fields, and that the documentation ZIM file is there.
5. **Smoke-test the published images** on kind or OpenShift Local, with the charts from the bundle's `charts/*.tgz` (the OCI charts exist only after publishing): a download, a reader Pod, a delete refused while the model is in use, and a full deletion. Clean up and check.
6. **Release notes**: New, Changed, Fixed, Upgrade (with **Action required** where needed), Known limits, Air-gapped install, and Tested, which says exactly what ran where and what was not tested. Write them to a file and `gh release edit vX.Y.Z --notes-file <file>`.
7. **Publish** when the maintainer says so: `gh release edit vX.Y.Z --draft=false --latest`. Wait for `helm-publish`; a GHCR "Tag ... not found" error there is transient, so `gh run rerun <id> --failed`. Then check that every chart pulls without a login at the version and names the right images, that the bundle URL answers 200, and that the documentation site deployed.

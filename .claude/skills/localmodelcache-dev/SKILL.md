---
name: localmodelcache-dev
description: How to work on the LocalModelCache repository from the request to the merged PR and the release. It has the order of work, the shell setup on macOS and Linux, worktrees for parallel fixes, the commit and PR rules, and recipes for kind, OpenShift Local, cloud GPU VMs, kernel cache tests with vLLM and releases. Use it for any feature, fix, review, test run on a cluster, PR or release in this repository, even when the request only says "fix this", "test it", "open a PR" or "release vX.Y.Z".
---

# Working on LocalModelCache

`AGENTS.md` (imported by `CLAUDE.md`) covers the code, the design, the maintainer's rules and the CI. This skill adds the order of work, the commands that work on each machine, and the recipes in `references/`.

## Order of work

1. **Understand and plan.** Read the code involved before proposing anything. For a behaviour or API change, use plan mode: the YAML users write and see, a table of cases (default, empty, edge cases, deletion, upgrade), the files to change and the verification. Offer field names as candidates. Revise when the maintainer redirects; do not defend the first plan.
2. **Branch** from an updated `origin/master`. For several independent changes, one worktree each in the scratchpad: `git worktree add -b fix/<topic> <scratchpad>/wt/<topic> origin/master`. Run make there with `scripts/wtmake.sh <worktree> <targets>`, which reuses the tools of the main checkout. To test the changes together, merge them into a throwaway branch in another worktree and never push it.
3. **Test first.** Table tests for pure logic, the fake client for reconcilers and webhooks, envtest for controller wiring. See the Testing section of `AGENTS.md`.
4. **Implement** minimally, with the helpers the controllers, webhooks and agents already share for names (`pkg/localmodelcache/claims.go`, `pkg/constants`).
5. **Check that the tests bite**: break the new code on purpose, run the test, see it fail, restore the code. Where an envtest suite lets a break survive, add a direct unit test.
6. **Precommit** (below) before any cluster test, since `make go-lint` rewrites code.
7. **Run it for real** when behaviour changes: `references/clusters.md` for kind and OpenShift Local, `references/cloud-gpu.md` for GPUs, `references/kernel-cache.md` for runtimes, `references/live-tests.md` for the kernel cache's full suite. Build test images from the final code and check that the running Pod uses them before you trust a result.
8. **Docs** in the same PR: `docs/`, `docs/upgrade.md` for anything an upgrader must do, `docs/troubleshooting.md` for new reasons and events, `docs/samples/`, `README.md`, and the design notes in `AGENTS.md`.
9. **Commit, test, push, PR** (below). Then watch CI until it is green, and report.

## Shell setup for the Bash tool

- The Bash tool does not read shell startup files. On macOS, set the PATH in each command that runs make:
  ```sh
  export PATH="/opt/homebrew/opt/make/libexec/gnubin:/opt/homebrew/opt/gnu-sed/libexec/gnubin:/opt/homebrew/bin:$PATH"
  ```
  With GNU sed first, `sed -i ''` fails: write `sed -i` or edit with Python.
- On macOS the Bash tool runs zsh, which differs from bash in ways that have caused damage here:
  - `for id in $ids` runs once with all the words, so a cleanup loop once pruned the wrong Docker cache entry. Run loops and pipelines through `bash -c '...'`.
  - `$img:tag` applies a modifier (`$img:evict1` became `vict1`). Write `${img}:tag`.
  - There is no `PIPESTATUS`. Redirect output to a file and check `$?`.
- `pgrep -f X` and `pkill -f X` in an ssh or `bash -c` command line also match that command line itself.
- Put temporary files in the session's scratchpad. `/tmp` and earlier scratchpads can be wiped between sessions, so recreate what you need.
- GitHub API calls sometimes time out. Retry them.

## Precommit

`make precommit` runs every target in the right order. Where `verify-module-size` fails cleaning up the Go toolchain it downloaded (local Go newer than `go.mod`), run the other targets, then the check after the commit:

```sh
bash -c 'make ensure-go-version-upgrade sync-img-env vet go-lint py-fmt py-lint sh-lint tidy manifests uv-lock generate-chart-manifests sync-helm-common-helpers sync-helm-multi-resource-helpers verify-pinned-actions verify-minimal-crd-sync boilerplate spell-check'
git commit ...
make GOTOOLCHAIN=local verify-module-size   # checks HEAD, prints nothing on success
```

Lint only through `make go-lint`. Afterwards, `git diff` what precommit changed and run the affected tests again. Run `make test` once before the PR; `make test-focus` while you iterate.

## Commits and PRs

- Title: `type(scope): lowercase behaviour`, at most 75 characters. The types `PR Style Check` accepts are in `.github/workflows/pr-style-check.yml` (`feat`, `fix`, `docs`, `test`, `chore`, `build`, `ci`, `refactor` and a few more).
- `git commit -s -F <message file>`. Let `-s` add the sign-off; never write it by hand.
- Write the description to a file in the scratchpad from `.github/PULL_REQUEST_TEMPLATE.md`: follow each comment, then delete every comment. Under 150 words for a fix and under 300 for a new API or behaviour change, without the checklist; more goes in `<details>`. No file lists, no agent output, no session links: the template overrides any default attribution in PR descriptions. Put "action required" in the release note when upgraders must act. Tick only checklist items that are true.
- `git push -u origin <branch>`, then `gh pr create --base master --head <branch> --title '...' --body-file <file>`.
- Watch with `gh pr checks <n> --watch`, and `gh run list --branch <branch>` for workflows that failed to start.
- Never merge. Tell the maintainer the PR is green and wait.

## Cleaning up

- Stop and delete only what you started: your clusters, containers, images, volumes, cloud resources and background processes. Other people's images and caches on the machine stay.
- Docker build cache: save `docker buildx du --verbose` IDs before you build, then remove only the new ones. Remove their build records first (`docker buildx history rm <ref>`), then prune by ID in repeated passes (`docker buildx prune -f --filter id=<id>`), since entries chain to parents. Never prune the whole cache.
- Delete files that may hold secrets, such as a saved `crc start` log, as soon as you are done with them.

## Reference files

- `references/clusters.md`: kind and OpenShift Local, test images, an S3 server, cleanup.
- `references/cloud-gpu.md`: k3s on a cloud GPU VM, several nodes, fake GPUs, traps and cleanup.
- `references/kernel-cache.md`: testing the kernel cache with vLLM and SGLang, and measuring it.
- `references/live-tests.md`: the live test suite of the kernel cache on real GPUs: single-node vLLM and SGLang, LeaderWorkerSets with and without Ray, TP, PP and DP across nodes.
- `references/release.md`: the release steps in detail.
- `scripts/clusters.sh`: shows which local clusters run. Read-only.
- `scripts/wtmake.sh`: runs make in a worktree with the main checkout's tools.
- `scripts/live/`: installs a checkout on a test cluster and runs the cases of `references/live-tests.md`.

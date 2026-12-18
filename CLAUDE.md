@AGENTS.md

## Claude Code

- Load the skill `localmodelcache-dev` (`.claude/skills/localmodelcache-dev/`) for any change, review, test run, PR or release here. It has the order of work, the shell setup and recipes for test clusters, cloud GPUs, the kernel cache and releases.
- `.claude/settings.json` allows the usual build, test and read-only `git` and `gh` commands, and asks before a merge, a push to `master`, a release tag or a release edit.
- Keep scratch files (PR bodies, kubeconfigs, test binaries, logs) in the session's scratchpad, never in the repository.

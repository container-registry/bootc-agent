# bootc-agent

Keeps a bootc machine on the image its registry tag points to. Checks the tag, updates, reboots, and rolls back if the new image fails its health check. No open ports needed.

## Commands

Everything runs through Task; `versions.env` pins the tool versions so a local run matches CI.

```bash
task setup    # install the pinned tools and the git hooks (once)
task check    # every gate CI runs
task --list   # everything else
```

Never inline a build or test command into a workflow. Add it to `Taskfile.yml` and have the workflow call
`task <name>`, or local and CI drift apart.

## Commits and pull requests

- Conventional commits, and every commit needs `git commit -s` (DCO). Both are enforced by git hooks and by CI.
- The repository squash-merges, so **the pull request title is the commit that lands** and the one
  release-please parses. Get the title right; individual commit subjects matter much less.
- `feat:` and `fix:` drive the version. See `docs/RELEASES.md`.
- `feat:` and `fix:` pull requests end the description with a `## Release Notes` section: notes when users
  are affected, otherwise `N/A`; a breaking (`!`) pull request always needs notes. At most 550 rendered characters, no headings, no alert boxes. It is shown
  under the pull request's entry in the release; criteria in `CONTRIBUTING.md`, "Release Notes".
- Do not hand-edit `CHANGELOG.md`, and never push a `v*` tag by hand. release-please owns both.

## Things that will waste your time if you do not know them

- **Every GitHub Action must be pinned to a full 40-character SHA with a `# vX.Y.Z` comment.** A gate in
  `hygiene.yml` fails the build otherwise.
- **Use `pull_request`, not `pull_request_target`.** GitHub restricts the second one on public repositories. A
  fork gets a read-only token, so a job that writes needs a same-repository `if`.
- **`.github/settings.yml` is applied to the live repository** on push to main. Treat it as production.
- **Never require a path-filtered workflow as a status check.** It does not report on a pull request that misses
  its filter and the check waits forever. Require the aggregate `required-checks` context.
- **The release pull request's workflow runs wait for a person's approval**, because `github-actions[bot]`
  pushed the branch. See `docs/RELEASES.md` before changing required checks.
- Before adding a linter rule or a workflow, check `.github/scripts/repo-lint.py` — the repository-consistency
  checks live there rather than in shell, so they can be run and tested locally.

## Layout

`docs/repo-automation.md` maps every workflow, config file and secret, and says when each is safe to delete.

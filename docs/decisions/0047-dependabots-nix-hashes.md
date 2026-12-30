# 0047 Dependabot's pull requests get their Nix hashes from a workflow

Status: Accepted
Date: 2026-12-30

## Why

Nix downloads the Go modules and the web app's `node_modules` only if they match a hash written in the repository. Dependabot changes `go.sum` and `web/bun.lock` and does not know those hashes, nor `third-party-notices.md`. So every one of its pull requests for Go or the web failed before CI had tried the update, and somebody had to fix each by hand, one hash of them taken from an arm64 runner's log.

## Decision

The workflow `dependabot-hashes` runs on Dependabot's pull requests into `develop`, works out the hashes and the notices, and pushes one commit with them to the pull request. A person still reviews and merges.

A push starts CI only if it comes from the `permaily-release` app, and that app can also write to `develop`. An update is code nobody here has read yet. So the two never meet:

1. **`compute` runs the pull request's code and has nothing to steal**: no secret, and a token that only reads a public repository. It runs Nix on x86_64 and arm64, installs packages without their scripts, and leaves the hashes and the notices as an artifact.
2. **`push` has the app's token and runs none of the pull request's code.** It uses `develop`'s script, which accepts only lines with a known key and a well-formed hash. It writes `nix/go.nix`, `nix/web.nix` and `third-party-notices.md` and nothing else, and pushes to a branch whose name starts with `dependabot/`, never forced.
3. **No step uses a cache.** `pull_request_target` shares the cache of `develop`, where the pull request's code could leave something for another workflow.

The event is `pull_request_target` because `pull_request` gives a run started by Dependabot no secrets. It takes the workflow from `develop`, so a pull request cannot change it. `scripts/nix-hashes.test.ts` holds the workflow to these rules.

A wrong hash cannot bring in anything: Nix refuses to build with it, on both platforms, in CI. What this does not protect from is a malicious update with its right hash, as before: that is for the review.

The commit says `[dependabot skip]`, so Dependabot still rebases its branch over it, which starts the workflow again.

## Not chosen

- **Pushing with the workflow's own token.** GitHub does not start CI for what it pushes.
- **Not checking the hashes**, or taking Nix's word during the build: the image would no longer be reproducible from the repository alone.
- **Leaving Go and the web out of Dependabot** and updating them from a workflow like `root-certificates`: Dependabot's grouping, ignore rules and release notes would have to be made again.

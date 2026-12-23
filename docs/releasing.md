# Releasing and deploying Conveyor

A release is a stable version tag on `main`. You push the tag, and the
release workflow builds and publishes it. The live servers then roll forward
to it on their own. No step changes a server by hand.

## Check before you tag

1. Fetch `main` and note its head commit.

   ```sh
   git fetch origin main
   git rev-parse origin/main
   ```

2. Confirm that the CI run for that commit succeeded.

   ```sh
   gh run list -R kidus-tiliksew/conveyor --branch main --workflow ci.yml -L 1
   ```

3. Read what the release contains. The tag ships every commit since the
   previous release, not only the change you want.

   ```sh
   git log --oneline "$(git describe --tags --abbrev=0 origin/main)..origin/main"
   ```

4. List new database migrations. Each server applies them when it starts.
   There is no separate migration command.

   ```sh
   git diff --name-only "$(git describe --tags --abbrev=0 origin/main)" origin/main \
     -- internal/store/postgres/migrations internal/store/singlestore/migrations
   ```

## Pick the version

Releases use `vMAJOR.MINOR.PATCH`. Raise the minor version for an ordinary
release, for example `v0.93.0` to `v0.94.0`. A tag with a hyphen, such as
`v0.94.0-rc.1`, is a prerelease. A prerelease does not move the `latest`
image, and the servers do not deploy it.

## Push the tag

Tag the exact `main` commit you checked, with an annotated tag:

```sh
git tag -a v0.94.0 <main-sha> -m v0.94.0
git push origin refs/tags/v0.94.0
```

The push starts `.github/workflows/release.yml`. That workflow:

1. Builds the four release archives and `checksums.txt` with
   `make release`.
2. Checks that the linux amd64 binaries report the tag as their version.
3. Pushes `ghcr.io/kidus-tiliksew/conveyor:<tag>` for linux amd64 and arm64.
   A stable tag also moves `ghcr.io/kidus-tiliksew/conveyor:latest`.
4. Creates the GitHub release with generated notes.
5. For a stable tag, starts the `[Staging] Conveyor release` workflow
   (`release.yaml`) in `funnelflux/conveyor-helm` through
   `workflow_dispatch`. A prerelease tag skips this step.

Step 5 needs the `CONVEYOR_HELM_DISPATCH_TOKEN` repository secret. The secret
holds a fine-grained personal access token with `Actions: Read and write` on
`funnelflux/conveyor-helm`. If the secret is not set, the step logs a notice
and starts nothing. A missing secret or a failed dispatch does not fail the
release. In both cases, run the `[Staging] Conveyor release` workflow by hand.

To follow the workflow until it ends:

```sh
gh run list -R kidus-tiliksew/conveyor --workflow release.yml -L 1
gh run watch <run-id> -R kidus-tiliksew/conveyor --exit-status
```

The run takes about six minutes.

## Watch the servers roll forward

Both servers report their version at `/v1/version`:

```sh
curl -s https://conveyor.funnelflux.com/v1/version
curl -s https://conveyor.kidus.sh/v1/version
```

| Server | Hosting | How it picks up a release |
|---|---|---|
| `conveyor.funnelflux.com` | GKE `main-staging`, through Argo CD | On a stable tag, `.github/workflows/release.yml` starts the `[Staging] Conveyor release` workflow (`release.yaml`) in `funnelflux/conveyor-helm` through `workflow_dispatch`, if `CONVEYOR_HELM_DISPATCH_TOKEN` is set. That workflow finds the latest stable release. It pins the image tag and digest in `values/main-staging.yaml` and commits to `master`. Argo CD applies the commit. |
| `conveyor.kidus.sh` | Railway | No workflow here or in `funnelflux/conveyor-helm` deploys it. On 2026-12-12, v0.94.0 reached `conveyor.funnelflux.com` 7 minutes after the release, and `conveyor.kidus.sh` still reported v0.93.0 40 minutes later. Redeploy its Railway service so it pulls the new image, then check `/v1/version`. |

A server reports the new version once its restart and migrations finish.
If a server still reports the old version after 30 minutes, read that
server's deploy logs before you tag again.

## Roll back

To roll `conveyor.funnelflux.com` back, revert the release commit in
`funnelflux/conveyor-helm`. You can also run its `[Staging] Conveyor release`
workflow by hand with an older version in its `version` input. An automatic
dispatch leaves `version` empty, so it never moves to an older release on its
own.

A rollback does not undo migrations that the newer release applied. Check
that the older release runs against the newer schema before you roll back.

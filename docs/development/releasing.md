# Releasing

How to cut a release. The pipeline is
[`.github/workflows/release.yml`](../../.github/workflows/release.yml) — a
`v*` tag runs four ordered jobs: candidate check → multi-arch image → Helm
charts → GitHub Release. Nothing else publishes artifacts.

## The one invariant

**The image tag is the bare version** (`v1.2.3` → `1.2.3`). `helm package
--app-version` stamps the same bare version into the operator chart, and the
chart's `image.tag` defaults to `.Chart.AppVersion`
(`charts/kube-headroom/templates/_helpers.tpl`). If the image were tagged
`v1.2.3`, a default `helm install` would pull a nonexistent image. The
workflow preserves this; don't "fix" it.

## Steps

1. **Prep the announcement first** — a news post under [`docs/news/`](../news/)
   (dated file, an entry in `index.md`, and in
   `website/.vitepress/config.mjs` both a sidebar link and a meta description
   in the `descriptions` map; without the description the post inherits the
   site-wide one and CI's site-metadata check fails), the matching
   `version` and `announcement` in
   [`website/release.json`](../../website/release.json), plus any landing-page
   copy updates. The landing page never spells the version out:
   `scripts/stamp-landing.py` substitutes `release.json` into it while
   assembling `dist/`, and fails the build on a bare version left in the
   sources. Open the PR but **hold the merge until after the tag**: the site
   must never advertise a release that doesn't exist. The release URL is
   predictable (`…/releases/tag/vX.Y.Z`), so content can be final beforehand.
   The same PR carries the curated release notes,
   [`docs/releases/vX.Y.Z.md`](https://github.com/karlkfi/kube-headroom/blob/main/docs/releases/README.md).

2. **Cut a release candidate first, every time.** Tag the tip of `main` (all
   release PRs merged, CI green), then upgrade from the previous release to the
   published artifacts on a dedicated kind cluster:

   ```sh
   git fetch origin main
   git tag -a vX.Y.Z-rc.1 -m "kube-headroom vX.Y.Z-rc.1" origin/main
   # The push runs only if the tag is at origin/main. If it does not, a tag of
   # that name is left from an earlier attempt and `git tag -a` refused to move
   # it: delete it with `git tag -d vX.Y.Z-rc.1`, then tag and check again.
   test "$(git rev-parse 'vX.Y.Z-rc.1^{commit}')" = "$(git rev-parse origin/main)" &&
     git push origin vX.Y.Z-rc.1
   ```

   Once the candidate's Release workflow has published, validate the upgrade
   from the previous release:

   ```sh
   make validate-candidate VERSION=vX.Y.Z-rc.N PREVIOUS=vA.B.C
   ```

   It creates a dedicated kind cluster (`kube-headroom-validate-candidate`,
   with its own kubeconfig) from `KIND_NODE_IMAGE`, installs cert-manager and
   the published `PREVIOUS` charts, a `HeadroomConfig` with `dryRun: false`,
   and three workload pods, then `helm upgrade`s both charts to the published
   candidate with no local build. It checks that the manager rolls out on the
   candidate's image, the `HeadroomConfig` keeps its UID and spec, recreated
   pods get a CPU limit and a status annotation, and the leader log has no
   `Reconciler error` lines; then that `helm rollback` of the operator and a
   second upgrade both complete. Only the operator rolls back: once the
   candidate's CRD changes the storage version, `status.storedVersions` lists
   the new one, and the apiserver refuses a previous CRD that omits it. Readings go to
   `tmp/validate-candidate-vX.Y.Z-rc.N.txt` (override with `OUT=`), each check
   marked `PASS` or `FAIL`, for the release notes' Validation section to cite;
   the target exits non-zero if any check fails, and deletes the cluster on
   exit (`KEEP_CLUSTER=true` keeps it for debugging). The release notes still
   record anything checked by hand beyond this, such as a second Kubernetes
   version via `KIND_NODE_IMAGE`.

   A failed candidate means fixing forward and cutting `rc.2`. Any tag with a
   `-` is a pre-release: the workflow pushes only its own image tag, never
   `:latest`, and marks its GitHub Release as a pre-release, so it never
   becomes the repository's Latest release. Confirm both after the candidate's
   workflow finishes: the first command prints `true`, and the second prints
   the same digest it did before the rc tag was pushed.

   ```sh
   gh release view vX.Y.Z-rc.N --json isPrerelease --jq .isPrerelease
   docker buildx imagetools inspect ghcr.io/karlkfi/kube-headroom:latest \
     --format '{{.Manifest.Digest}}'
   ```

   Once the final release ships, delete the rc tags, releases, and ghcr package
   versions. Each multi-arch push makes five package versions: the tagged
   index and four untagged children (an image and an attestation for each of
   amd64 and arm64). An rc's cleanup deletes all five. The children's digests
   are in the index:

   ```sh
   docker buildx imagetools inspect --raw ghcr.io/karlkfi/kube-headroom:X.Y.Z-rc.N \
     | jq -r '.manifests[].digest'
   ```

   Deleting a version removes every tag on it, so first list the versions
   with their tags and check the rc index carries only its own tag and none of
   its children is also listed under the final release's index:

   ```sh
   gh api --paginate /users/karlkfi/packages/container/kube-headroom/versions \
     --jq '.[] | [.id, .name, (.metadata.container.tags | join(","))] | @tsv'
   gh api -X DELETE /users/karlkfi/packages/container/kube-headroom/versions/<id>
   ```

3. **Tag the release** once a candidate passes. The commit can differ from the
   newest candidate's only in docs-only paths: anything under `docs/` or
   `website/`, or a Markdown file at the repo root such as `README.md`.
   Anything else is code the candidate never ran, so cut another candidate.
   The check compares against the highest-numbered rc, so to ship an earlier
   candidate's commit after abandoning a later one, cut `rc.N+1` at that commit.

   ```sh
   git tag -a vX.Y.Z -m "kube-headroom vX.Y.Z" <commit>
   scripts/check-release-candidate.sh vX.Y.Z
   # The push runs only if the tag is at <commit>. If it does not, a tag of that
   # name is left from an earlier attempt and `git tag -a` refused to move it:
   # delete it with `git tag -d vX.Y.Z`, then tag and check again.
   test "$(git rev-parse 'vX.Y.Z^{commit}')" = "$(git rev-parse '<commit>^{commit}')" &&
     git push origin vX.Y.Z
   ```

   The workflow's first job runs the same script and fails before anything
   publishes, on a final tag that breaks the rule or has no `vX.Y.Z-rc.N` tag
   at all. A refused tag stays pushed, so delete it
   (`git push origin :refs/tags/vX.Y.Z`) before re-tagging.

4. **Watch the Release workflow** (candidate check → image → charts → release,
   in that order —
   charts are gated on the image so a failed build can't publish a chart
   pointing at a missing image).

5. **Verify the artifacts publicly** — from an unauthenticated client, so a
   ghcr package that silently landed private fails loudly:

   ```sh
   docker pull ghcr.io/karlkfi/kube-headroom:X.Y.Z          # bare version
   docker manifest inspect ghcr.io/karlkfi/kube-headroom:X.Y.Z  # amd64 + arm64
   helm pull oci://ghcr.io/karlkfi/charts/kube-headroom --version X.Y.Z
   helm pull oci://ghcr.io/karlkfi/charts/kube-headroom-crds --version X.Y.Z
   gh release view vX.Y.Z    # install notes present
   ```

   If a pull 403s, flip that package to Public at
   <https://github.com/users/karlkfi/packages> (three packages:
   `kube-headroom`, `charts/kube-headroom`, `charts/kube-headroom-crds`).

6. **Publish the notes.** The workflow creates the Release with generated notes,
   so replace them, adding the digests to the file first:

   ```sh
   gh release edit vX.Y.Z --notes-file docs/releases/vX.Y.Z.md
   ```

7. **Merge the announcement PR.** The website deploys on merge to `main`;
   confirm the post and banner at <https://kube-headroom.dev>.

## Versioning notes

- Chart `version` and `appVersion` are stamped from the tag at package time —
  the `0.1.0` values checked into `charts/*/Chart.yaml` are dev placeholders.
- The CRDs chart's checked-in `appVersion: v1beta1` tracks API maturity, but
  the release pipeline stamps it with the release version like the operator
  chart; API-maturity progression is
  [its own plan](../plan/api-version-progression.md).

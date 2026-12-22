# CI/CD Workflows

`ci.yml` runs on pull requests and pushes without production secrets. It covers
backend tests, race tests, `go vet`, frontend lint/build, Docker image builds,
Compose validation, and the deployment script test suite
(`deploy/scripts/deploy_scripts_test.sh`). That suite stubs `docker`, `curl` and
`nginx` on `PATH`, so it needs no daemon or privileges: it exercises slot
selection, the transactional Nginx switch and its restore-on-failure paths, and
the preflight checks.

`ci.yml`'s `swagger-docs` job regenerates `server/docs` with the pinned `swag`
version from `server/Dockerfile` and fails on any diff. The image build already
regenerates the spec, so the binary is always current; this guards the
*committed* copy, which is what `pages.yml` publishes.

`ci.yml`'s `route-contract` job tests `tools/cmsmodel` and fails when
`docs/model/contract.txt` no longer matches the server code. To fix it, run
`go -C tools/cmsmodel run . -repo ../..` from the repo root and commit the file.

`publish.yml` runs only from a successful `CI` workflow run on `main` that was
triggered by a trusted push. It validates
`github.event.workflow_run.head_sha` as a 40-character hexadecimal SHA and
publishes backend and frontend GHCR images tagged only with that full SHA.

`deploy.yml` runs on the narrowly labelled self-hosted runner inside the Drexel
VPN. Automatic deployments use the trusted publish run `head_sha`; manual
deployments accept an already-published image SHA as data only. Deployment code
is always checked out from the protected default branch, never from the supplied
image SHA.

`rollback.yml` is manual (`workflow_dispatch`) and switches Nginx back to the
other slot, which is already running the previous release. It pulls no images, so
it holds no `packages` permission. It shares the `delta-production-deploy`
concurrency group with `deploy.yml`, so a rollback can never interleave with a
deployment. `slot: auto` targets whichever slot is currently inactive; `blue` or
`green` names one explicitly. Rollback only moves traffic between the two slots
already up; to recover an *older* image SHA, run `deploy.yml` manually with it.

`pages.yml` publishes the committed Swagger spec as a static Swagger UI site on
GitHub Pages (<https://drexeltriangle.github.io/triangle-cms/>). It is independent
of the CI -> Publish -> Deploy chain: no `packages` permission, no slot, never on
the self-hosted runner. Swagger UI's assets are vendored
into the artifact at build time from a pinned `swagger-ui-dist`, so the published
page loads nothing from a third-party CDN at runtime.

`tla.yml` runs `docs/model/tla/check.sh` on pull requests that change the specs
or a Go file they model. It checks the specs, not the Go code; see
[`docs/model/tla/README.md`](../../docs/model/tla/README.md). It is skipped on
other PRs, so do not make it a required check.

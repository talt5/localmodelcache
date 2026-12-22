# Development

You need Go (the version in `go.mod`), GNU make 4 or later, and Helm. On macOS, also install GNU sed. The
Makefile prints how to set both up. `make help` lists the targets. The common ones:

| Target | Does |
| --- | --- |
| `make test` | Go unit and envtest suites. |
| `make test-focus PKG=… RUN=…` | One package or test, while you iterate. |
| `make precommit` | Formatting, lint, code generation and chart sync. Run it before committing. |
| `make manifests` | Regenerates CRDs, RBAC and deepcopy after API or RBAC marker changes. |
| `make docker-build docker-push` | Builds and pushes the controller and node agent images (`KO_DOCKER_REPO`, `TAG`). |
| `make deploy-helm` | Installs the charts from this checkout. |
| `make airgapped-bundle` | Builds the air-gapped bundle of this version. |
| `make airgapped-docs` | Builds only the bundle's documentation into `dist/`: the site as a ZIM file for Kiwix. It fails if a page loads something from the network or links to a file of the repository on GitHub. |
| `make docs-site`, `make docs-serve` | Builds the documentation site from `docs/` and `mkdocs.yml` into `site/`, or previews it at http://localhost:8000. Add a new page to `nav` in `mkdocs.yml`. |

## Release

1. Set the version in `deps.env`, `charts/_common/common-sections.yaml` and the `Chart.yaml` files,
   run `make precommit`, and merge it to `master`. In the same pull request, bring the
   [compatibility list](https://github.com/talt5/localmodelcache#compatibility) in `README.md` up to date:
   the version it is for, what that release works with, and what it was tested with. It covers only that
   release, so drop what was tested with earlier ones. `TestCompatibilityList` fails until the list names
   the new version. The workflow *Runtime caches* fails when the newest vLLM or SGLang brought in caches
   that nobody decided on: add those with kernels to the built-in ones in the same pull request, as
   `hack/release-check/README.md` says.
2. Push the tag, such as `v0.2.0`, on that merge commit. The workflows publish the images and attach
   the air-gapped bundle to a draft release.
3. Check that every image the chart names can be pulled from GHCR without a login. A new package starts
   private.
4. Complete the notes and publish the release, which also publishes the charts and deploys the
   documentation site of its tag to GitHub Pages.

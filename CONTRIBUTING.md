# Contributing

Thanks for helping improve the DigitalHub proxy. Start with the
[README](README.md) (what it is, how to configure and build it) and
[docs/](docs/README.md) (design, request processing, implementation choices).

## Security issues

**Never report a security issue in a public issue or pull request.** Follow
[SECURITY.md](SECURITY.md) and write to the maintainers privately.

The same applies when you fix one: commit messages, pull request descriptions
and code comments describe the new **behaviour**, not the weakness it closes.
Coordinate the fix with the maintainers first.

## Reporting bugs and proposing changes

Open a GitHub issue with:

- what you were doing: use case, client (console, `dhcli`, other), request;
- what you expected and what happened: status code, response, Envoy access log line;
- your version (commit) and the relevant values from your `envs/<env>.yaml`, with real hostnames redacted if you prefer;
- **no** tokens, cookies or other credentials.

For larger changes, open an issue to discuss the design before writing code.

## Development setup

Requirements: `make`, Go 1.26+ and Helm ≥ 4.3. Docker and `kubectl` are optional.

```sh
make test         # Lua unit tests only (Go only)
make check        # helm lint, render every environment, go vet, all tests (no Docker or kubectl)
make validate     # optional: validate the rendered Envoy config with the pinned Envoy image (Docker)
make image        # optional: build the tunnel gateway image (Docker); on kind: `kind load docker-image`, and tunnel.imagePullPolicy: IfNotPresent
```

To try a change on a local cluster, see
[Local environment](README.md#local-environment-kind-minikube) in the README.

## Making changes

- **Everything deployed comes from the Helm chart; nothing in it is hardcoded.**
  - Templates live in `chart/templates/` and `chart/files/`; defaults in `chart/values.yaml`; environment values in `envs/<env>.yaml`.
  - A new value goes into `chart/values.yaml` (default and comment) and `chart/values.schema.json`; into `envs/example.yaml` only if it is required, and into `envs/test.yaml` if the tests need it.
- **Rendering is Helm with built-in functions only.** Don't add a custom renderer or post-processing.
- **Lua filters.**
  - They are plain Lua, never templated. Their environment settings come from `dh_config.lua` (rendered from `chart/files/dh_config.lua.tmpl`, data only), loaded once when the filter loads and checked by `DH.configure`.
  - Keep `DH.decide` a pure function of the request table and the config.
  - Keep Envoy calls that suspend the script (`body()`, `respond()`) outside `pcall`.
  - Any error must fail closed.
- **Headers.** The proxy strips only the headers listed in `chart/files/dh_headers.lua` (plus the `auth` cookie pair). Add a header there before relying on it.
- **Scope.** This repository is about the proxy, not the infrastructure under it: no gateways, ingress controllers, NetworkPolicies or cluster setup.
- **Tests: keep them few.** Update the tests a change breaks. Discuss new tests in the pull request.
- **Docs.** A change in behaviour, configuration or design updates the matching document in `docs/` (and the README for operator-facing changes) in the same pull request.

## Pull requests

- One focused change per pull request.
- `make check` passes. CI runs `make check` and `make validate` on every pull request.
- Describe the change in terms of behaviour and configuration, and point out anything operators must do when upgrading.

## Releases (maintainers)

A release is a tag; the release workflow does the rest (see
[Releases](docs/implementation.md#releases) for the rules and the versioning policy).

1. Open a pull request that sets the new `version` in `chart/Chart.yaml` (and `appVersion` if the Envoy release changed). Put any upgrade step for operators in its description.
2. Merge it into `main`.
3. Tag the merged commit and push the tag:

   ```sh
   git tag -s v<version> -m "v<version>" <commit>
   git push origin v<version>
   ```

4. Follow the `Release` workflow run. It checks the tag against the chart version, that the commit is on `main`, `make check`, `make validate` and that the version isn't published yet, as a chart or as a gateway image. Then it builds the tunnel gateway image (`linux/amd64`, `linux/arm64`) and pushes it as `ghcr.io/scc-digitalhub/tunnel-gateway:<version>`, writes that image, pinned by digest, into the packaged chart's `tunnel.image`, pushes the chart to `oci://ghcr.io/scc-digitalhub/charts/digitalhub-proxy`, moves the image's `:latest` tag and creates the GitHub Release.
5. Add the upgrade steps to the release notes if the change needs any.

If a check fails, nothing is published: fix it on `main`, then move the tag (or tag a new version). A published version is never replaced; a fix is a new version.

Coding agents working in this repository follow [AGENTS.md](AGENTS.md).

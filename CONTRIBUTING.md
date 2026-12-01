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
- `make check` passes. Say whether you also ran `make validate`.
- Describe the change in terms of behaviour and configuration, and point out anything operators must do when upgrading.

Coding agents working in this repository follow [AGENTS.md](AGENTS.md).

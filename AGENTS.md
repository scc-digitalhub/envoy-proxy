# AGENTS.md

Instructions for coding agents working in this repository.

## 1. You do not commit

**You never commit by yourself.** This covers `git commit`, `git commit --amend`, `git merge`, `git rebase`, `git cherry-pick`, `git stash` and `git push`, or anything else that creates or rewrites commits or moves refs.

- Leave your changes in the working tree, then tell the user what changed and suggest a commit message.
- The user reviews and commits.
- This holds even when a plan step, a script or another document says "commit". Stop and hand over instead.
- Read-only git (`status`, `diff`, `log`, `show`, `blame`) is fine.
- Creating or switching branches only when the user asks.

## 2. Scope: THE proxy, not the infrastructure

This repo is about **the DigitalHub proxy in the platform**: its Envoy config, its Lua filters, its helper services (tunnel gateway, `dh-authz`), and the manifests that deploy them.

It is **not** about the infrastructure below: cluster setup, gateways (`atlas-gateway` and the platform gateways), NetworkPolicies, CNI, DNS, certificates, kind clusters.
- Don't add manifests or tooling for those.
- Don't design security that depends on them (e.g. "only the proxy can reach X" via NetworkPolicy). If the infrastructure matters for a decision, write it down as an assumption or a question for the user.
- The only infrastructure objects in `k8s/` attach the proxy to what exists: an Ingress or an HTTPRoute (chosen by `k8s.expose`), and traffic policies on those routes.

## 3. Source of truth

- **[docs/](docs/README.md)** describes the proxy as it is: design and use cases, request processing, implementation choices, security model.
- **Keep the docs current.** A change to behaviour, configuration or a design choice updates the matching document in the same change.
- The implementation plan for future work is kept outside the repository; tasks come from the user.
- If a task seems to need a change to a design decision or a security property recorded in `docs/`, **stop and ask**. Don't work around it.

## 4. Security rules (never relax)

- **Never disclose a weakness in public.** This repository and its history are public, and the proxy runs in production. No description of a vulnerability, of a past or present weakness, or of how to exploit it goes into docs, code comments, test names or comments, commit messages (including the ones you suggest), pull requests or issues. Describe changes by the **behaviour** they implement. Report findings to the user only, in the conversation. External reporters follow [SECURITY.md](SECURITY.md).
- **Fail closed.** Any error in the auth path denies: Lua errors, `dh-authz` down, core or STS down.
- **Credentials never reach workloads.** Before upstream, strip `authorization` and the `auth` cookie pair. Leave the user's other cookies alone.
- **Strip only the headers we handle** (described in `docs/request-processing.md`, list in `chart/files/dh_headers.lua`). Don't add blanket header stripping, and don't forward a new internal header without adding it to the contract.
- **Never log** tokens, cookies or `authorization`. Log `sub` and the target.
- **Proxy model only.** No feature may open a path from a workload to a user's machine, or let a user's machine bridge other hosts into workloads. No listen, bind or reverse modes in the gateway; clients bind to loopback by default.
- Don't use `forward_payload_header`, and don't use `claim_to_headers` for the token.
- Don't change global Envoy timeouts. Set timeouts per route.

## 5. Repository layout

| Path | Contents |
|---|---|
| `chart/` | The Helm chart. `values.yaml` (every value, with its default and documentation), `values.schema.json` (required values, formats, no unknown keys), `templates/` (manifests: only the proxy's own components, i.e. ConfigMap, Deployment, Service, PDB, and the Ingress or HTTPRoute attaching it to an existing controller or gateway; no platform gateways, no NetworkPolicies), `files/` (Envoy config template; Lua filters as plain Lua, `dh_pre.lua`, `dh_post.lua`, `dh_headers.lua`; and `dh_config.lua.tmpl`, the only rendered Lua: data, the filters' environment settings) |
| `envs/` | `example.yaml` (required values only; operators copy it to `envs/<env>.yaml`) and `test.yaml` (test suite). Other env files are personal and gitignored. |
| `test/` | Tests only: Lua unit tests (`test/lua`, with an Envoy handle mock and the tests' `dh_config.lua`), checks on the rendered output (`test/render`), shared vectors (`test/vectors`: `hosts.json` for the host filter, run by Lua; `targets.json` for tunnel targets, run by Lua and Go). Go unit tests stay next to their package. No reference or golden data. |
| `internal/hostpolicy` | The tunnel target parsing in Go, for the gateway (the grammar of `dh_pre.lua`'s tunnel branch, not its host policy); tested against `test/vectors/targets.json`. |
| `internal/tunnel`, `cmd/tunnel-gateway` | The tunnel gateway (server side of [docs/tunnel-protocol.md](docs/tunnel-protocol.md)): a sidecar on `127.0.0.1`, configured from the environment; its `Dockerfile` (`make image`). |
| `tools/unpack` | Writes the rendered ConfigMap's files to `build/<env>/config/`. Not a renderer. |
| `.github/workflows/` | `ci.yaml` (`make check`, `make validate`, dry-run package on pull requests and `main`) and `release.yaml` (on a `v<version>` tag: builds and pushes the tunnel gateway image, pins it in the packaged chart's values, publishes the chart to GHCR; see docs/implementation.md, Releases). Actions pinned by commit SHA. |
| `build/<env>/` | Generated and gitignored: `manifests.yaml` (`helm template`) and `config/` (the ConfigMap's files). |

**If it's built, nothing in it is hardcoded.** Any value that can differ between environments (hosts, names, ports, images, replicas, resources) is a value: add it to `chart/values.yaml` (with its default and a comment), to `chart/values.schema.json`, and to `envs/test.yaml` if the tests need it; to `envs/example.yaml` only if it is required. Never hardcode an environment value in a template or in Lua. `TestNoHardcodedEnvValues` enforces this by rendering the `test` env.

## 6. Working rules

- Envoy: one image, pinned by digest in `chart/values.yaml` (`image`), used by `make validate` and the Deployment. After a config change, run `make validate` when Docker is available.
- Lua: keep the decision logic pure (`decide(req, cfg)`), and keep Envoy calls that yield (`respond`, `body`) outside `pcall`.
- Lua stays plain Lua: never template the filters. Environment settings go in `chart/files/dh_config.lua.tmpl` (data only), are loaded with `require` when the filter loads (never per request), and are checked in `DH.configure`. Add a new setting to the unit tests' config (`test/lua/dh_config.lua`) too.
- **Tests: keep them few.** Don't add new or regression tests by default. Update existing tests a change breaks. If a test seems important, ask the user explicitly before adding it.
- Go: standard layout, `go vet` clean, table-driven tests, no new dependency without saying why.
- Keep changes scoped to the task. Note unrelated problems in your hand-over; don't fix them in passing.
- Sibling repos (`../digitalhub-core`, `../digitalhub-cli`, `../digitalhub-console`) are read-only references. Changes there are separate work items.

## 7. Commands

`make check` is the entry point (needs Go and Helm; no Docker or kubectl). `make validate` needs Docker and is optional. There is no end-to-end harness (decided; see docs/implementation.md).

**Rendering is Helm, not custom code.** Templates use only Helm's built-in functions; shared snippets go in `chart/templates/_helpers.tpl`. Don't add a custom renderer or post-processing. If a template needs logic, keep it in the template or in the target code (e.g. Lua), and keep it small. Validate values in `values.schema.json`, not with template `fail`s.

| Command | What it does |
|---|---|
| `make render` | `helm template` with `envs/<env>.yaml` → `build/<env>/manifests.yaml`, plus `build/<env>/config/` (the ConfigMap's files) |
| `make lint` | `helm lint --strict` with every environment's values |
| `make test` | Lua unit tests only (Go only: no Helm, no render) |
| `make validate` | `envoy --mode validate` for every environment |
| `make check` | lint + render + `go vet` + all tests (rendered-output checks and Lua unit tests) |

## 8. Hand-over

End each task with:
- the task ID;
- the files changed;
- which commands ran and their results (paste failures, don't summarise them away);
- what you couldn't verify;
- a suggested commit message.

Then stop. The user commits.

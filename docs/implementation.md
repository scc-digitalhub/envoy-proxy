# Implementation choices

Each choice is listed with its reason, so it can be revisited knowingly.

## Proxy

**Envoy, statically configured.**
- The proxy started as a hand-written Envoy config, and Envoy already does the hard parts: JWT validation with remote JWKS, DNS-based dynamic upstreams, WebSockets, CORS, health checks.
- A static config is enough: nothing changes at runtime except the services, which DNS resolves. No control plane (xDS) to run.
- The image is pinned by digest (`envoy/IMAGE`) and is the same one `make validate` uses.

**Lua for routing and stripping, not a custom service.**
- The routing rules (four modes, `/auth`, the host filter) are small and stateless. Lua runs them in-process with no extra hop and nothing else to deploy.
- They are split into two filters because they need to run at two points: `dh_pre` before `jwt_authn` (it must turn the cookie into a header and pick the target), and `dh_post` after it (it must see the verified token, and be the last thing before the request leaves).

**`dh_pre` is a pure function plus a thin wrapper.**
- `DH.decide(req, cfg)` takes a plain table and returns header operations or a direct response. It never calls Envoy, so it is unit-tested outside Envoy.
- The wrapper does the Envoy calls and runs everything under `pcall`, so an error fails closed (500) instead of skipping checks. Only `body()` and `respond()`, which suspend the script, stay outside `pcall`, as Envoy requires.

**Settings are rendered into the Lua as literals.**
- `DH.CFG` (proxy host, local domain, CORS origins, whitelist, scheme…) is written into the generated Lua file at build time.
- Reading them per request, e.g. from route metadata, was rejected: it would cost a lookup on every request.

**One list of handled headers.**
- `envoy/headers.yaml` is the single list of headers the proxy reads, strips at entry, strips before upstream, or sets. Both Lua filters render from it.
- The proxy strips only those, plus the `auth` cookie pair, and leaves everything else alone. Workloads keep their own cookies and headers.

**CORS.**
- The `cors` filter answers every CORS preflight (`forward_not_matching_preflights: false`). A proxy shouldn't send unauthenticated preflights to workloads, so workloads can't set their own CORS policy for other origins.
- The `/auth` response is produced by Lua *before* the `cors` filter, so the filter never sees it. `dh_pre` adds the CORS headers itself, from the same origin lists.
- Moving `cors` before Lua would remove that duplication. It was rejected because it can't be verified without a running test harness, and getting it wrong breaks the console login.

**Health and lifecycle.**
- A separate listener with Envoy's standard `health_check` filter. Nothing custom, and the admin interface stays on localhost.
- A native `preStop` sleep (`k8s.drain_seconds`, 30s) keeps the pod serving while it is removed from the load balancers. No `sleep` binary is needed in the image.
- A PDB with `maxUnavailable: 1`: one pod stays up with two replicas, and node drains are never blocked with one.

**Local and self-contained setups.**
- `public_scheme: http` gives a cookie the browser keeps without TLS (`SameSite=Lax`, no `Secure`).
- `proxy_endpoint` may carry a port. It is kept in redirects and stripped wherever a bare host is needed.
- So the browser flow works over a plain `kubectl port-forward`.

## Configuration and build

**Everything deployed is rendered; nothing in it is hardcoded.**
- Templates: `envoy/*.tmpl`, `k8s/proxy/*.yaml.tmpl`.
- Values: one `envs/<env>.yaml` per environment, plus `envoy/IMAGE`.
- `envs/` in the repository holds only `template.yaml` (operators copy it; required values are `CHANGE_ME`, and rendering refuses a file that still has one) and `test.yaml` (the test suite). Operators' environment files are gitignored.

**gomplate, not a custom renderer.**
- [gomplate](https://docs.gomplate.ca) v4.3.3 is run with `go run` at a pinned version, so it isn't a module dependency.
- Templates use only its built-ins: quoting, `printf`, regex replace, `file.Read`, SHA-256, `fail`.
- The values file is the root context, and a missing key is an error.
- Rejected alternatives:
  - a hand-written Go renderer (too much custom code for templating);
  - logic-less templates like mustache (they can't quote values safely for YAML or Lua);
  - Helm (heavier than needed, and the platform's existing charts are what this is moving away from).

**Kustomize as the output format.**
- `make render` writes a flat `build/<env>/`: Envoy config, Lua filters, manifests and a `kustomization.yaml`. That kustomization sets the namespace and generates the ConfigMap from the rendered config.
- Deploy with `kubectl apply -k build/<env>`, or ship the directory to a CD system.
- The ConfigMap keeps a **fixed name**. The Deployment carries a `checksum/config` annotation, the SHA-256 of the rendered config, so a config change still rolls the pods.

**Exposure is a choice.** `k8s.expose`:
- `ingress`: a standard Ingress, with class, optional TLS secret and pass-through annotations;
- `gateway`: a Gateway API HTTPRoute on an existing Gateway;
- `none`: only the Service.

Both the Ingress and the HTTPRoute route the same hosts: the proxy host, its wildcard, and `*.<local_domain>`.

## Scope

This repository is about **the proxy**, not the infrastructure under it.
- It doesn't manage gateways, ingress controllers, NetworkPolicies, DNS, certificates or clusters.
- The only infrastructure objects it creates attach the proxy to what already exists (Ingress or HTTPRoute).
- Its security doesn't depend on network isolation.
- Client configuration (core's `DHCORE_PROXY`, the console's `REACT_APP_DHCORE_PROXY`) lives in those components.

## Testing

**Few, targeted tests.** New tests are added only where they guard something important; behaviour changes update the existing tests.

| Suite | What it covers |
|---|---|
| `test/lua` | `dh_pre` and `dh_post` as rendered for the test environment, run with [gopher-lua](https://github.com/yuin/gopher-lua) (Lua 5.1) inside `go test`, with a small mock of Envoy's request/response handles (`mock_envoy.lua`): routing modes, `/auth`, cookies, CORS preflights, fail-closed behaviour, the open-redirect guard, `dh_post` stripping and identity. |
| `test/vectors/hosts.json` | Host filter cases, as data. |
| `test/render` | The rendered output: every environment renders, no hardcoded values, test hooks only in the test env, image pinned, manifest values and checksum, kustomization contents. |

- **gopher-lua instead of LuaJIT.** Envoy runs LuaJIT; the filters use only the standard Lua 5.1 library. gopher-lua keeps the tests inside `go test`, with no extra image.
- **Envoy itself:** `make validate` runs the pinned image in validate mode, which also compiles the Lua. It is optional (needs Docker).
- **No end-to-end harness.** A Docker Compose harness with a fake core and test upstreams was designed and deliberately skipped. Behaviour that only a running Envoy shows was checked by hand on a single Envoy container with the rendered test config:
  - `/auth`, including the http mode with a port;
  - CORS preflight termination;
  - the health endpoint;
  - 401 / 403 outcomes.

`make check` runs everything that needs no Docker or kubectl: render, `go vet`, all tests.

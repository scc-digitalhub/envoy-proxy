# Implementation choices

Each choice is listed with its reason, so it can be revisited knowingly.

## Proxy

**Envoy, statically configured.**
- The proxy started as a hand-written Envoy config, and Envoy already does the hard parts: JWT validation with remote JWKS, DNS-based dynamic upstreams, WebSockets, CORS, health checks.
- A static config is enough: nothing changes at runtime except the services, which DNS resolves. No control plane (xDS) to run.
- The image is pinned by digest (`image` in the chart's values; the schema rejects an unpinned one), and `make validate` uses the same one.

**Lua for routing and stripping, not a custom service.**
- The routing rules (four modes, `/auth`, the host filter) are small and stateless. Lua runs them in-process with no extra hop and nothing else to deploy.
- They are split into two filters because they need to run at two points: `dh_pre` before `jwt_authn` (it must turn the cookie into a header and pick the target), and `dh_post` after it (it must see the verified token, and be the last thing before the request leaves).

**`dh_pre` is a pure function plus a thin wrapper.**
- `DH.decide(req, cfg)` takes a plain table and returns header operations or a direct response. It never calls Envoy, so it is unit-tested outside Envoy.
- The wrapper does the Envoy calls and runs everything under `pcall`, so an error fails closed (500) instead of skipping checks. Only `body()` and `respond()`, which suspend the script, stay outside `pcall`, as Envoy requires.

**The Lua filters are plain Lua; their settings are loaded once, at startup.**
- `dh_pre.lua` and `dh_post.lua` are never templated. They are deployed exactly as they are in the repository, and the unit tests load those same files.
- The settings (proxy endpoint, local domain, CORS origins, whitelist, scheme, debug) are one rendered data module, `dh_config.lua` (`return { ... }`). It is the only rendered Lua, and it contains no logic.
- Envoy runs a Lua filter's top-level code once per worker when it loads the filter. There `dh_pre` loads the module with `require` (`LUA_PATH`, set in the Deployment, points to the config directory) and `DH.configure` checks it. Per request, reading a setting is reading a field of a table, exactly as with values written into the code.
- An invalid config raises an error at load time, and Envoy refuses to start: a pod with a broken config never becomes ready.
- Rejected alternatives:
  - reading the settings per request, e.g. from route metadata (a lookup on every request);
  - rendering the settings into the filter code (the code would no longer be plain Lua, and the tests would depend on a render);
  - environment variables (lists such as CORS origins would have to be packed into strings).
- Test-only behaviour (`test_hooks`) is not a setting any environment can render. Only the unit tests' config enables it.

**One list of handled headers.**
- `chart/files/dh_headers.lua` is the single list of headers the proxy reads, strips at entry, strips before upstream, or sets. Both Lua filters load it with `require`.
- The proxy strips only those, plus the `auth` cookie pair, and leaves everything else alone. Workloads keep their own cookies and headers.

**CORS.**
- The `cors` filter answers every CORS preflight (`forward_not_matching_preflights: false`). A proxy shouldn't send unauthenticated preflights to workloads, so workloads can't set their own CORS policy for other origins.
- The `/auth` response is produced by Lua *before* the `cors` filter, so the filter never sees it. `dh_pre` adds the CORS headers itself, from the same origin lists.
- Moving `cors` before Lua would remove that duplication. It was rejected because it can't be verified without a running test harness, and getting it wrong breaks the console login.

**Timeouts for streams and WebSockets.**
- Envoy's route `timeout` counts from the end of the request to the end of the response. Its 15s default cut long streamed responses (SSE, LLM completions); WebSockets escaped it only because an upgraded request never ends.
- The default route therefore has no total timeout by default (`timeouts.request: 0s`) and closes a stream only when it is idle (`timeouts.idle`, 300s), so plain requests, streams and WebSockets share one rule: they live as long as data flows.
- Both are set per route, not globally. The HTTPRoute carries the same request timeout, so the Gateway doesn't cut streams earlier.
- gRPC was left out: it needs HTTP/2 from the front end to the proxy, which is configured outside this chart.

**Health and lifecycle.**
- A separate listener with Envoy's standard `health_check` filter. Nothing custom, and the admin interface stays on localhost.
- A native `preStop` sleep (`k8s.drainSeconds`, 30s) keeps the pod serving while it is removed from the load balancers. No `sleep` binary is needed in the image.
- A PDB with `maxUnavailable: 1`: one pod stays up with two replicas, and node drains are never blocked with one.

**Local and self-contained setups.**
- `publicScheme: http` gives a cookie the browser keeps without TLS (`SameSite=Lax`, no `Secure`).
- `proxyEndpoint` may carry a port. It is kept in redirects and stripped wherever a bare host is needed.
- So the browser flow works over a plain `kubectl port-forward`.

**The tunnel gateway is a small Go sidecar** (`cmd/tunnel-gateway`, `internal/tunnel`; protocol in [tunnel-protocol.md](tunnel-protocol.md)), in the proxy pod with `tunnel.enabled`.
- Envoy carries the WebSocket to it as an ordinary upgrade; the gateway opens the TCP connection to the target and copies bytes between the two. A Wasm filter can't open that connection, and the session logic (keepalive, the close at the token's expiry) doesn't fit a filter.
- A separate container next to Envoy, listening on `127.0.0.1` only: just Envoy can reach it, so it can trust the identity headers Envoy sets without network policies or shared secrets. The Envoy image stays the stock one, pinned by digest; the gateway has its own small image (distroless, non-root, base images pinned by digest).
- It trusts Envoy for authorization, as for identity: which hosts may be reached is decided by `dh_pre` (and `jwt_authn`) before a request gets there. Its only job is the tunnel. It parses the target with the same grammar as `dh_pre` (`internal/hostpolicy`, shared vectors), so it dials exactly what was checked, and dials before accepting the upgrade, so a `101` means the target is connected.
- `github.com/gorilla/websocket`: control frames are in our hands. Pings and pongs are written without a deadline, so behind data held up by flow control they wait instead of failing, and a slow reader never ends a session.
- Bounded resources: fixed 32 KiB buffers per direction, a 32 KiB read limit, no queue between the two directions (backpressure instead of memory), a total session limit.
- Shutdown: on SIGTERM it refuses new tunnels (`draining`), closes its sessions with `1001` (waiting `tunnel.drainSeconds` for the close handshakes), and keeps answering until Envoy's own drain window ends (`k8s.drainSeconds`), then exits. Its close frames travel back through Envoy, which is still serving: Envoy gets SIGTERM only after its `preStop` sleep. The gateway has no `preStop`.
- Probes: liveness only, an exec probe (`tunnel-gateway healthcheck` calls `/healthz` on `127.0.0.1`; kubelet probes can't reach loopback). Readiness stays Envoy's, so a gateway restart never takes HTTP traffic out of the Service; tunnels get a `503` without `X-DH-Tunnel-Error` meanwhile. `/healthz` stays `200` while draining, so the liveness probe never kills a draining gateway.
- Configured from the environment, rendered from the values; read-only root filesystem.
- Logs: JSON lines on stdout (`log/slog`), one per tunnel when it closes (user, target, bytes each way, duration, close code and reason) and one per target it can't reach; never tokens or payload. No metrics endpoint yet: the per-tunnel line is the record of sessions. Fields in the README (Deploy, Tunnel logs).

**Envoy's side of tunnels is one virtual host** (`tunnel.<proxy host>`, only with `tunnel.enabled`).
- `dh_pre` checks every tunnel request before `jwt_authn`, with a branch of its own that runs first, so nothing of the HTTP logic (cookie copy, routing modes, forwarded headers) applies on that host.
- The flag and the host are always in `dh_config.lua`: with tunnels off, `dh_pre` still recognises the host and answers `503 disabled`, instead of a `403` from the host filter.
- Both routes allow WebSocket upgrades. Envoy refuses an upgrade on a route without them with an empty `403` before any filter runs, which would hide `dh_pre`'s `404` for unknown paths (the signal a client gets for an unknown protocol version).

**Bare hosts are qualified through filter state** (`targetNamespace`). `dh_pre` writes `<host>.<namespace>:<port>` into the internal header `x-dh-target`; Envoy's `set_filter_state` filter turns it into `envoy.upstream.dynamic_host`, which the dynamic forward proxy resolves instead of `Host`. So the workload keeps seeing the bare `Host` it always saw, and no route or cluster depends on the namespace. The port is always explicit: with a host alone, the dynamic forward proxy connects to port 80.

## Configuration and build

**One Helm chart; nothing deployed is hardcoded.**
- `chart/` holds everything deployed: `templates/` (the manifests), `files/` (the Envoy config template, the plain Lua filters and the template of their settings), `values.yaml` and `values.schema.json`.
- Helm renders the Envoy config, `dh_config.lua` and the manifests from the values. It never touches the Lua filters: the ConfigMap carries them unchanged.
- An environment is one values file, `envs/<env>.yaml`, that sets the required values and overrides only what differs from the chart's defaults. `envs/` in the repository holds only `example.yaml` (operators copy it) and `test.yaml` (the test suite); operators' environment files are gitignored.
- Templates use only Helm's built-in functions; the few shared snippets are in `templates/_helpers.tpl`.

**The schema checks the values.** `values.schema.json` makes required values mandatory, checks hosts, origins, ports, enums (`publicScheme`, `k8s.expose`) and the pinned image, and rejects unknown keys, so a typo in an environment file fails the render instead of silently using a default.

**Why Helm (after gomplate).**
- The first version rendered with gomplate into a kustomize directory. Helm does natively what that setup needed extra steps for: the config checksum (`include … | sha256sum`), value validation (the schema, instead of a `CHANGE_ME` check and template `fail`s), defaults with per-environment overrides (instead of a complete copy of every value per environment).
- Operators and CD systems (Argo CD, Flux) take a chart and a values file directly, and a self-contained platform can install the chart as a dependency.
- `make render` still produces plain manifests (`helm template`) for those who deploy without Helm.
- Rejected alternatives:
  - a hand-written Go renderer (too much custom code for templating);
  - logic-less templates like mustache (they can't quote values safely for YAML or Lua);
  - gomplate + kustomize (the first version; see above).

**Rendered output.**
- `make render` writes `build/<env>/manifests.yaml` (`helm template`) and `build/<env>/config/`, the ConfigMap's files as the pod sees them, for review, the tests and `make validate`. A small unpacker (`tools/unpack`) extracts them; it does no rendering.
- The manifests set no namespace: resources go to the release namespace (`helm -n`, or `kubectl apply -n`).
- The ConfigMap keeps a **fixed name**. The Deployment carries a `checksum/config` annotation, a hash of the ConfigMap, so a change to the config or the Lua rolls the pods.

**Exposure is a choice.** `k8s.expose`:
- `ingress`: a standard Ingress, with class, optional TLS secret and pass-through annotations;
- `gateway`: a Gateway API HTTPRoute on an existing Gateway;
- `none`: only the Service.

Both the Ingress and the HTTPRoute route the same hosts: the proxy host, its wildcard, and `*.<localDomain>`.

## Releases

**The chart is published as an OCI artifact on GHCR**, `oci://ghcr.io/scc-digitalhub/charts/digitalhub-proxy`, next to the platform's other charts.
- OCI only, no classic Helm repository (`index.yaml` on GitHub Pages): Helm, Argo CD and Flux all install from OCI, and there is no index to maintain.
- Each release is also a GitHub Release carrying the package, `envs/example.yaml` and the release notes.

**A tag publishes, nothing else.** A maintainer pushes `v<version>`; `.github/workflows/release.yaml` publishes only when:
- the tag equals `v` + `version` in `chart/Chart.yaml` (the workflow never rewrites the version; the tagged commit is what is published, with `tunnel.image` pinned, see below);
- the tagged commit is on `main`;
- `make check` and `make validate` pass (the CI workflow, `.github/workflows/ci.yaml`, which also runs on every pull request and push to `main`);
- the version is not in the registry yet, as a chart or as a gateway image tag. Published versions are never overwritten: a fix is a new version.

A version with a pre-release part (`0.2.0-beta.1`) makes a GitHub pre-release; Helm installs it only when it is named. Who may push release tags is a repository setting (a tag ruleset on `v*`), outside the code.

**The release builds the tunnel gateway image** and the published chart names it.
- `ghcr.io/scc-digitalhub/tunnel-gateway`, for `linux/amd64` and `linux/arm64`, tagged with the chart version (and `:latest`, moved once the chart is published). Images are built only by the release, never on `main` or pull requests.
- The repository's `values.yaml` names `:latest`, for local testing. Before packaging, the release writes `tunnel-gateway:<version>@sha256:<digest>` into `tunnel.image`, so a published chart always runs the image built from the same commit. That line is the only difference between the tagged files and the package; the workflow checks it.
- Before pushing anything, the release checks that neither the chart version nor the image tag exists, then pushes the image, then the chart. The image is built with the `docker buildx` CLI on the runner, without third-party actions; the Dockerfile cross-compiles, so no emulation is needed.

**Versioning.** SemVer on the chart `version`; `appVersion` is the Envoy release the chart runs. The tunnel gateway image takes the chart version.
- The schema rejects unknown keys, so renaming or removing a value breaks existing values files: that is a breaking change (major; minor while the chart is `0.x`), with the upgrade step in the release notes.
- A new optional value or a behaviour change: minor. A fix, or an Envoy patch update (`image` and `appVersion`): patch.

**Supply chain of the workflows.** Actions are pinned by commit SHA, like the Envoy image by digest. Each job gets only the token permissions it needs: `contents: read` for the checks, `contents: write` and `packages: write` for the publish job alone.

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
| `test/lua` | `dh_pre` and `dh_post` loaded straight from `chart/files/` with the tests' config (`test/lua/dh_config.lua`), so neither Helm nor a render is needed (`make test`). Run with [gopher-lua](https://github.com/yuin/gopher-lua) (Lua 5.1) inside `go test`, with a small mock of Envoy's request/response handles (`mock_envoy.lua`): routing modes, `/auth`, cookies, CORS preflights, fail-closed behaviour, the open-redirect guard, `dh_post` stripping and identity. |
| `test/vectors/hosts.json`, `test/vectors/targets.json` | Host filter cases and tunnel target cases (raw query → accepted, 400 or 403), as data. The Lua filter runs both; the gateway's parser (`internal/hostpolicy`) runs `targets.json`, where a 403 case must parse, so Lua and Go can't disagree on which target a query names. |
| `test/render` | The rendered output: every environment renders, the Lua filters are deployed unchanged, no hardcoded values, no environment renders test hooks, image pinned, no namespace set, manifest values and checksum, exposure. |

- **gopher-lua instead of LuaJIT.** Envoy runs LuaJIT; the filters use only the standard Lua 5.1 library. gopher-lua keeps the tests inside `go test`, with no extra image.
- **Envoy itself:** `make validate` runs the pinned image in validate mode, which also compiles the Lua. It is optional (needs Docker).
- **No end-to-end harness.** A Docker Compose harness with a fake core and test upstreams was designed and deliberately skipped. Behaviour that only a running Envoy shows was checked by hand on a single Envoy container with the rendered test config:
  - `/auth`, including the http mode with a port;
  - CORS preflight termination;
  - the health endpoint;
  - 401 / 403 outcomes;
  - streaming and WebSockets through the full filter chain with a signed token: an SSE stream longer than 15s arriving event by event, WebSockets staying open while messages flow, authenticating with the cookie, and both closing after `timeouts.idle` of silence.

`make check` runs everything that needs no Docker or kubectl: `helm lint`, render, `go vet`, all tests. The chart was also installed on a kind cluster: pod ready, `/auth` in http mode with a port, a config change rolling the pods.
